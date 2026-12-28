// Package log is a tiny debug logger. Every line has a namespace, and
// UPCAST_DEBUG=<namespaces> says which of them are written.
package log

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"time"
)

var (
	mu       sync.Mutex
	enabled  map[string]bool
	allOn    bool
	anySpec  bool
	initDone bool
)

// Usual are the namespaces whose debug lines a server writes without UPCAST_DEBUG: what it takes to
// see from the log why something did not play.
const Usual = "upcast:main,upcast:cast,upcast:server,upcast:keystone,upcast:session,upcast:encoder,upcast:scanner," +
	"upcast:library,upcast:loader,upcast:decide,upcast:playback,upcast:readiness,upcast:hls,upcast:ffmpeg"

// Init enables namespaces from a comma-separated list; empty enables all.
func Init(namespaces string, debug bool) {
	mu.Lock()
	defer mu.Unlock()
	initDone = true
	enabled = map[string]bool{}
	anySpec = namespaces != ""
	if debug {
		allOn = true
	}
	for _, ns := range strings.Split(namespaces, ",") {
		ns = strings.TrimSpace(ns)
		if ns == "" {
			continue
		}
		if strings.HasSuffix(ns, "*") {
			prefix := strings.TrimSuffix(ns, "*")
			for _, k := range []string{prefix} {
				enabled[k] = true
			}
			anySpec = true
			allOn = allOn || prefix == ""
		} else {
			enabled[ns] = true
		}
	}
}

func on(ns string) bool {
	if !initDone {
		return false
	}
	if allOn {
		return true
	}
	if !anySpec {
		return false
	}
	for p := range enabled {
		if strings.HasPrefix(ns, p) {
			return true
		}
	}
	return false
}

func Infof(ns, format string, args ...interface{}) {
	line := fmt.Sprintf("[%s] %s %s", time.Now().Format("15:04:05.000"), ns, fmt.Sprintf(format, args...))
	mu.Lock()
	fmt.Println(line)
	mu.Unlock()
	// Also keep it in the bounded in-memory tail (ring.go) for /diagnostics.
	record(line, false)
}

func Debugf(ns, format string, args ...interface{}) {
	mu.Lock()
	on := on(ns)
	mu.Unlock()
	if on {
		Infof(ns, format, args...)
	}
}

// everyLast remembers when each DebugfEvery key last logged.
var (
	everyMu   sync.Mutex
	everyLast = map[string]time.Time{}
)

// maxEveryKeys bounds everyLast: past it, keys idle longer than an hour are dropped.
const maxEveryKeys = 4096

// DebugfEvery is Debugf for a condition re-checked on every poll (a download
// still in progress, re-seen every few seconds): it logs the first time key is
// seen and then at most once per every, instead of on each check. Those repeats
// were two thirds of the server log.
func DebugfEvery(ns, key string, every time.Duration, format string, args ...interface{}) {
	mu.Lock()
	enabled := on(ns)
	mu.Unlock()
	if !enabled {
		return
	}
	now := time.Now()
	everyMu.Lock()
	if last, ok := everyLast[key]; ok && now.Sub(last) < every {
		everyMu.Unlock()
		return
	}
	if len(everyLast) >= maxEveryKeys {
		for k, t := range everyLast {
			if now.Sub(t) > time.Hour {
				delete(everyLast, k)
			}
		}
	}
	everyLast[key] = now
	everyMu.Unlock()
	Infof(ns, format, args...)
}

func Errorf(ns, format string, args ...interface{}) {
	line := fmt.Sprintf("[%s] %s ERROR %s", time.Now().Format("15:04:05.000"), ns, fmt.Sprintf(format, args...))
	mu.Lock()
	fmt.Fprintln(os.Stderr, line)
	mu.Unlock()
	// Also keep it in the bounded in-memory tail (ring.go) for /diagnostics.
	record(line, true)
}
