package store

import (
	"slices"
	"sync"
)

// listeners are the functions to call when something with a name happens: a setting changes, a
// playlist is removed.
type listeners struct {
	mu  sync.Mutex
	all []*listener
}

type listener struct {
	event string
	call  func(v interface{})
}

// add calls f at each such event, until the function it returns is called.
func (l *listeners) add(event string, f func(v interface{})) (remove func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	added := &listener{event, f}
	l.all = append(l.all, added)
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.all = slices.DeleteFunc(l.all, func(x *listener) bool { return x == added })
	}
}

// tell calls them in the order they were added, and without the lock: one of them may add or remove
// another.
func (l *listeners) tell(event string, v interface{}) {
	l.mu.Lock()
	all := slices.Clone(l.all)
	l.mu.Unlock()
	for _, x := range all {
		if x.event == event {
			x.call(v)
		}
	}
}
