package transcode

import (
	"os"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// RemoveDir removes folders of segments and fonts. Windows refuses that as long as somebody has a file
// in one open, like a device that is still loading a segment, or was started in it: it holds the folder
// for up to a tenth of a second after an ffmpeg has ended. So it is tried for a third of a second here,
// and then for a minute and a half in the background. What is left after that goes when the server
// starts the next time (source.SweepScratch).
func RemoveDir(dirs ...string) {
	wait := 10 * time.Millisecond
	try := func(until time.Duration) (err error) {
		for {
			if dirs, err = removeAll(dirs); err == nil || wait > until {
				return err
			}
			time.Sleep(wait)
			wait *= 2
		}
	}
	if try(200*time.Millisecond) == nil {
		return
	}
	go func() {
		if err := try(time.Minute); err != nil {
			log.Errorf("upcast:ffmpeg", "stays until the next start: %v", err)
		}
	}()
}

// removeAll returns those that are still there, and why the last one is.
func removeAll(dirs []string) (left []string, why error) {
	for _, d := range dirs {
		if err := os.RemoveAll(d); err != nil {
			left, why = append(left, d), err
		}
	}
	return left, why
}
