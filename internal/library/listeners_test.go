package library

import "testing"

// Listeners made by the same line of code are told apart when one of them stops listening.
func TestListenerRemovesItself(t *testing.T) {
	var l listeners[int]
	var got [3]int
	var remove [3]func()
	for i := range got {
		remove[i] = l.add(func(n int) { got[i] += n })
	}
	remove[1]()
	l.tell(1)
	remove[1]()
	l.tell(1)
	if want := [3]int{2, 0, 2}; got != want {
		t.Errorf("heard %v, want %v", got, want)
	}
}
