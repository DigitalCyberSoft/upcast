package library

import (
	"slices"
	"sync"
)

// listeners are the functions that want to hear of one kind of event.
type listeners[T any] struct {
	mu  sync.Mutex
	fns []*func(T)
}

// add has fn called on every event, until the function it returns is called.
func (l *listeners[T]) add(fn func(T)) (remove func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	added := &fn
	l.fns = append(l.fns, added)
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.fns = slices.DeleteFunc(slices.Clone(l.fns), func(f *func(T)) bool { return f == added })
	}
}

// tell calls them, without the lock so that they may add and remove listeners themselves.
func (l *listeners[T]) tell(event T) {
	l.mu.Lock()
	fns := l.fns
	l.mu.Unlock()
	for _, fn := range fns {
		(*fn)(event)
	}
}
