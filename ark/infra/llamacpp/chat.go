package llamacpp

import (
	"strings"
	"unicode/utf8"
)

// DefaultChatStops defines standard stop sequences for ChatML.
var DefaultChatStops = []string{
	"<|im_end|>",
	"<|endoftext|>",
	"<|im_start|>",
}

// FormatChatML converts a slice of ChatMessage into standard ChatML prompt format.
func FormatChatML(messages []ChatMessage) string {
	var sb strings.Builder
	for _, m := range messages {
		role := strings.TrimSpace(m.Role)
		if role == "" {
			role = "user"
		}
		sb.WriteString("<|im_start|>")
		sb.WriteString(role)
		sb.WriteString("\n")
		sb.WriteString(m.Content)
		sb.WriteString("<|im_end|>\n")
	}
	// Prompt assistant turn
	sb.WriteString("<|im_start|>assistant\n")
	return sb.String()
}

// UTF8StreamBuffer handles incomplete multi-byte UTF-8 sequences across streaming chunks.
type UTF8StreamBuffer struct {
	buf []byte
}

// NewUTF8StreamBuffer creates an initialized UTF-8 streaming buffer.
func NewUTF8StreamBuffer() *UTF8StreamBuffer {
	return &UTF8StreamBuffer{
		buf: make([]byte, 0, 128),
	}
}

// Feed appends incoming bytes and flushes all complete UTF-8 code points.
func (u *UTF8StreamBuffer) Feed(chunk []byte) string {
	u.buf = append(u.buf, chunk...)
	if len(u.buf) == 0 {
		return ""
	}

	validLen := 0
	i := 0
	for i < len(u.buf) {
		r, size := utf8.DecodeRune(u.buf[i:])
		if r == utf8.RuneError && size == 1 {
			// Incomplete UTF-8 sequence at the end of buffer
			if !utf8.FullRune(u.buf[i:]) {
				break
			}
		}
		validLen = i + size
		i += size
	}

	if validLen == 0 {
		return ""
	}

	out := string(u.buf[:validLen])
	u.buf = append([]byte(nil), u.buf[validLen:]...)
	return out
}

// Flush returns any remaining bytes as string.
func (u *UTF8StreamBuffer) Flush() string {
	if len(u.buf) == 0 {
		return ""
	}
	out := string(u.buf)
	u.buf = nil
	return out
}

// StopDetector checks for stop word matches in a streaming text token flow.
type StopDetector struct {
	stops []string
	buf   string
}

// NewStopDetector initializes a detector with the given stop words.
func NewStopDetector(stops []string) *StopDetector {
	clean := make([]string, 0, len(stops))
	for _, s := range stops {
		if s != "" {
			clean = append(clean, s)
		}
	}
	return &StopDetector{stops: clean}
}

// Process processes incoming text.
// Returns:
// - emit: text safe to emit to the caller.
// - stopped: true if a stop word has been encountered.
func (s *StopDetector) Process(incoming string) (emit string, stopped bool) {
	s.buf += incoming

	// Check if any stop word is present in s.buf
	for _, stop := range s.stops {
		if idx := strings.Index(s.buf, stop); idx >= 0 {
			emit = s.buf[:idx]
			s.buf = ""
			return emit, true
		}
	}

	// Check if s.buf ends with a prefix of any stop word
	maxPrefixLen := 0
	for _, stop := range s.stops {
		for l := 1; l < len(stop) && l <= len(s.buf); l++ {
			if strings.HasSuffix(s.buf, stop[:l]) {
				if l > maxPrefixLen {
					maxPrefixLen = l
				}
			}
		}
	}

	if maxPrefixLen > 0 {
		safeLen := len(s.buf) - maxPrefixLen
		emit = s.buf[:safeLen]
		s.buf = s.buf[safeLen:]
		return emit, false
	}

	emit = s.buf
	s.buf = ""
	return emit, false
}

// FlushRemaining returns any residual buffer when generation terminates without hitting a stop sequence.
func (s *StopDetector) FlushRemaining() string {
	res := s.buf
	s.buf = ""
	return res
}

const (
	channelOpenTag  = "<|channel>"
	channelCloseTag = "<channel|>"
)

// Gemma4ChatStops defines standard stop sequences for Google Gemma 4 models.
var Gemma4ChatStops = []string{
	"<turn|>",
	"<|turn>",
	"<eos>",
}

// IsGemma4Model reports whether the given architecture or model identifier corresponds to Gemma 4.
func IsGemma4Model(archOrName string) bool {
	lower := strings.ToLower(strings.TrimSpace(archOrName))
	return strings.Contains(lower, "gemma4") || strings.Contains(lower, "gemma-4")
}

// FormatGemma4 converts a slice of ChatMessage into the Google Gemma 4 canonical turn format.
func FormatGemma4(messages []ChatMessage) string {
	var sb strings.Builder
	for _, m := range messages {
		role := strings.TrimSpace(m.Role)
		switch role {
		case "", "user":
			role = "user"
		case "assistant", "model":
			role = "model"
		case "system", "developer":
			role = "system"
		}
		sb.WriteString("<|turn>")
		sb.WriteString(role)
		sb.WriteString("\n")
		sb.WriteString(strings.TrimSpace(m.Content))
		sb.WriteString("<turn|>\n")
	}
	sb.WriteString("<|turn>model\n")
	return sb.String()
}

// FormatChatForModel formats messages using the appropriate template and returns default stop sequences.
func FormatChatForModel(archOrName string, messages []ChatMessage) (string, []string) {
	if IsGemma4Model(archOrName) {
		stops := make([]string, 0, len(Gemma4ChatStops)+len(DefaultChatStops))
		stops = append(stops, Gemma4ChatStops...)
		stops = append(stops, DefaultChatStops...)
		return FormatGemma4(messages), stops
	}
	stops := append([]string(nil), DefaultChatStops...)
	return FormatChatML(messages), stops
}

// StripChannelBlocks removes `<|channel>...<channel|>` blocks (e.g. Gemma 4 thought blocks) from text.
func StripChannelBlocks(text string) string {
	f := NewChannelStreamFilter()
	out := f.Process(text)
	out += f.Flush()
	return strings.TrimLeft(out, "\r\n")
}

// ChannelStreamFilter strips `<|channel>...<channel|>` blocks in a streaming token flow,
// buffering partial tag prefixes across chunk boundaries.
type ChannelStreamFilter struct {
	buf         string
	inChannel   bool
	emittedAny  bool
}

// NewChannelStreamFilter initializes a streaming channel filter.
func NewChannelStreamFilter() *ChannelStreamFilter {
	return &ChannelStreamFilter{}
}

// Process feeds incoming text and returns the portion safe to emit immediately.
func (f *ChannelStreamFilter) Process(incoming string) string {
	f.buf += incoming
	var out strings.Builder

	for len(f.buf) > 0 {
		if f.inChannel {
			if idx := strings.Index(f.buf, channelCloseTag); idx >= 0 {
				f.buf = f.buf[idx+len(channelCloseTag):]
				f.inChannel = false
				continue
			}
			// Keep only a possible partial prefix of channelCloseTag to bound memory.
			keep := trailingTagPrefixLen(f.buf, channelCloseTag)
			if keep > 0 {
				f.buf = f.buf[len(f.buf)-keep:]
			} else {
				f.buf = ""
			}
			break
		}

		if idx := strings.Index(f.buf, channelOpenTag); idx >= 0 {
			chunk := f.buf[:idx]
			if !f.emittedAny {
				chunk = strings.TrimLeft(chunk, "\r\n")
			}
			if chunk != "" {
				out.WriteString(chunk)
				f.emittedAny = true
			}
			f.buf = f.buf[idx+len(channelOpenTag):]
			f.inChannel = true
			continue
		}

		keep := trailingTagPrefixLen(f.buf, channelOpenTag)
		safeLen := len(f.buf) - keep
		if safeLen > 0 {
			chunk := f.buf[:safeLen]
			if !f.emittedAny {
				chunk = strings.TrimLeft(chunk, "\r\n")
			}
			if chunk != "" {
				out.WriteString(chunk)
				f.emittedAny = true
			}
			f.buf = f.buf[safeLen:]
		}
		break
	}

	return out.String()
}

// Flush emits any remaining buffered text outside an open channel block.
func (f *ChannelStreamFilter) Flush() string {
	if f.inChannel || len(f.buf) == 0 {
		f.buf = ""
		return ""
	}
	res := f.buf
	if !f.emittedAny {
		res = strings.TrimLeft(res, "\r\n")
	}
	f.buf = ""
	if res != "" {
		f.emittedAny = true
	}
	return res
}

func trailingTagPrefixLen(s, tag string) int {
	maxLen := 0
	for l := 1; l < len(tag) && l <= len(s); l++ {
		if strings.HasSuffix(s, tag[:l]) {
			maxLen = l
		}
	}
	return maxLen
}
