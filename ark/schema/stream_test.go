package schema

import (
	"errors"
	"io"
	"testing"
	"time"
)

func TestPipe_NormalAndEOF(t *testing.T) {
	t.Parallel()

	sr, sw := Pipe[string](2)
	go func() {
		defer sw.Close()
		sw.Send("a", nil)
		sw.Send("b", nil)
	}()

	var got []string
	for {
		v, err := sr.Recv()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Recv error = %v", err)
		}
		got = append(got, v)
	}
	sr.Close()

	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got = %v, want [a b]", got)
	}
}

func TestPipe_EarlyReaderCloseUnblocksWriter(t *testing.T) {
	t.Parallel()

	sr, sw := Pipe[int](1)
	writerDone := make(chan bool, 1)

	go func() {
		defer sw.Close()
		if closed := sw.Send(1, nil); closed {
			writerDone <- true
			return
		}
		// Second send fills buffer; third would block unless sr.Close() unblocks it.
		_ = sw.Send(2, nil)
		closed := sw.Send(3, nil)
		writerDone <- closed
	}()

	v, err := sr.Recv()
	if err != nil || v != 1 {
		t.Fatalf("first Recv = (%d, %v), want (1, nil)", v, err)
	}
	sr.Close()
	sr.Close() // idempotent

	select {
	case closed := <-writerDone:
		if !closed {
			t.Fatal("expected writer Send to report closed=true after sr.Close()")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("writer goroutine leaked / remained blocked after sr.Close()")
	}
}

func TestPipe_ErrorPropagationAndArrayReader(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("boom")
	sr, sw := Pipe[string](1)
	sw.Send("", wantErr)
	sw.Close()

	if _, err := sr.Recv(); !errors.Is(err, wantErr) {
		t.Fatalf("Recv error = %v, want %v", err, wantErr)
	}

	arr := StreamReaderFromArray([]int{10, 20})
	defer arr.Close()
	for _, want := range []int{10, 20} {
		got, err := arr.Recv()
		if err != nil || got != want {
			t.Fatalf("Recv = (%d, %v), want (%d, nil)", got, err, want)
		}
	}
	if _, err := arr.Recv(); err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}
}
