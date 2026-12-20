package schema

import (
	"io"
	"sync"
)

type streamItem[T any] struct {
	val T
	err error
}

// StreamReader consumes values produced by a paired StreamWriter.
type StreamReader[T any] struct {
	ch        <-chan streamItem[T]
	done      chan struct{}
	closeOnce sync.Once
}

// StreamWriter publishes values to a paired StreamReader.
type StreamWriter[T any] struct {
	ch        chan<- streamItem[T]
	done      <-chan struct{}
	closeOnce sync.Once
}

// Pipe creates a connected StreamReader and StreamWriter pair with the given buffer capacity.
func Pipe[T any](cap int) (*StreamReader[T], *StreamWriter[T]) {
	if cap < 0 {
		cap = 0
	}
	ch := make(chan streamItem[T], cap)
	done := make(chan struct{})
	return &StreamReader[T]{
			ch:   ch,
			done: done,
		}, &StreamWriter[T]{
			ch:   ch,
			done: done,
		}
}

// StreamReaderFromArray creates a closed StreamReader pre-populated with items.
func StreamReaderFromArray[T any](items []T) *StreamReader[T] {
	sr, sw := Pipe[T](len(items))
	for _, item := range items {
		sw.Send(item, nil)
	}
	sw.Close()
	return sr
}

// Recv returns the next item from the stream, or io.EOF when the writer has closed and drained.
func (r *StreamReader[T]) Recv() (T, error) {
	var zero T
	item, ok := <-r.ch
	if !ok {
		return zero, io.EOF
	}
	if item.err != nil {
		return zero, item.err
	}
	return item.val, nil
}

// Close signals the producer that the consumer is no longer reading.
func (r *StreamReader[T]) Close() {
	r.closeOnce.Do(func() {
		close(r.done)
	})
}

// Send writes a value or error to the stream. It returns true if the reader has closed.
func (w *StreamWriter[T]) Send(chunk T, err error) (closed bool) {
	select {
	case <-w.done:
		return true
	default:
	}

	select {
	case <-w.done:
		return true
	case w.ch <- streamItem[T]{val: chunk, err: err}:
		return false
	}
}

// Done returns a channel that is closed when the paired StreamReader is closed.
func (w *StreamWriter[T]) Done() <-chan struct{} {
	return w.done
}

// Close marks the stream as finished. Calling Close multiple times is safe.
func (w *StreamWriter[T]) Close() {
	w.closeOnce.Do(func() {
		close(w.ch)
	})
}
