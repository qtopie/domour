package tool

import (
	"context"
	"fmt"
	"strings"

	"github.com/qtopie/sniphunt/pkg/search"
)

const (
	grepDefaultMaxResults = 100
	grepMaxResultsCap     = 500
	grepMaxContextLines   = 5
	grepMaxLineChars      = 500
)

var defaultGrepIgnoreDirs = []string{
	".git",
	"node_modules",
	"vendor",
	".venv",
	"__pycache__",
}

func truncateSearchLine(s string) string {
	trimmed := strings.TrimSpace(s)
	if len(trimmed) <= grepMaxLineChars {
		return trimmed
	}
	return trimmed[:grepMaxLineChars] + "...(truncated)"
}

// NewSearchGrepTool returns a ToolSpec for the 'grep_search' internal tool.
func NewSearchGrepTool() ToolSpec {
	spec := NewInternalTool("grep_search", "Search file contents using sniphunt (regex, fixed-string, case-insensitive, context lines, .gitignore, and files-only supported)", func(ctx context.Context, command Command) (Result, error) {
		pattern, ok := command.Input["pattern"].(string)
		if !ok || strings.TrimSpace(pattern) == "" {
			return Result{}, fmt.Errorf("pattern is required for grep_search")
		}

		rawDir, _ := command.Input["dir"].(string)
		if strings.TrimSpace(rawDir) == "" {
			rawDir = "."
		}
		dir := resolveToolPath(rawDir, command.Meta)

		s := search.NewSearcher()
		s.SkipBinary = true
		s.Ignore = append([]string(nil), defaultGrepIgnoreDirs...)

		if extRaw, ok := command.Input["extensions"]; ok {
			if exts, ok := extRaw.([]string); ok {
				s.Extensions = exts
			} else if extStr, ok := extRaw.(string); ok {
				s.Extensions = strings.Split(extStr, ",")
			}
		}

		caseInsensitive, _ := command.Input["case_insensitive"].(bool)
		fixedStrings, _ := command.Input["fixed_strings"].(bool)
		filesOnly, _ := command.Input["files_only"].(bool)
		s.CaseInsensitive = caseInsensitive
		s.FixedStrings = fixedStrings
		s.FilesOnly = filesOnly

		contextLines := toInt(command.Input["context_lines"])
		if contextLines < 0 {
			contextLines = 0
		}
		if contextLines > grepMaxContextLines {
			contextLines = grepMaxContextLines
		}
		if !filesOnly {
			s.ContextLines = contextLines
		}

		maxResults := toInt(command.Input["max_results"])
		if maxResults <= 0 {
			maxResults = grepDefaultMaxResults
		}
		if maxResults > grepMaxResultsCap {
			maxResults = grepMaxResultsCap
		}

		matchChan, errChan := s.Search(ctx, dir, pattern)

		var results []string
		count := 0

		for {
			select {
			case <-ctx.Done():
				return Result{}, ctx.Err()
			case err, ok := <-errChan:
				if ok && err != nil {
					return Result{}, fmt.Errorf("search failed: %w", err)
				}
				if !ok {
					errChan = nil
				}
			case match, ok := <-matchChan:
				if !ok {
					matchChan = nil
				} else if count < maxResults {
					if filesOnly {
						results = append(results, match.Path)
					} else if contextLines > 0 {
						var block strings.Builder
						startLine := match.LineNum - len(match.Before)
						for idx, b := range match.Before {
							fmt.Fprintf(&block, "%s-%d- %s\n", match.Path, startLine+idx, truncateSearchLine(b))
						}
						fmt.Fprintf(&block, "%s:%d: %s", match.Path, match.LineNum, truncateSearchLine(string(match.Text)))
						for idx, a := range match.After {
							fmt.Fprintf(&block, "\n%s-%d- %s", match.Path, match.LineNum+1+idx, truncateSearchLine(a))
						}
						results = append(results, block.String())
					} else {
						results = append(results, fmt.Sprintf("%s:%d: %s", match.Path, match.LineNum, truncateSearchLine(string(match.Text))))
					}
					count++
				}
			}

			if matchChan == nil && errChan == nil {
				break
			}
		}

		sep := "\n"
		if contextLines > 0 && !filesOnly {
			sep = "\n--\n"
		}
		observation := strings.Join(results, sep)
		if observation == "" {
			observation = "No matches found."
		} else if count >= maxResults {
			observation += fmt.Sprintf("\n... (showing first %d results)", maxResults)
		}

		return Result{
			Observation: observation,
			Done:        true,
			Meta: map[string]string{
				"dir":     dir,
				"pattern": pattern,
				"count":   fmt.Sprintf("%d", count),
			},
		}, nil
	})
	spec.Capabilities = []ToolCapability{ToolCapReadOnly}
	return spec
}
