package transcode

import (
	"os"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// RemoveDir removes a folder of segments or fonts. Windows refuses that as long as somebody has a file
// in it open, like a device that is still loading a segment, or is running in it, like an ffmpeg that is
// about to end. It is then tried again in the background, for a minute and a half. What is left after
// that goes when the server starts the next time (source.SweepScratch).
func RemoveDir(dir string) {
	err := os.RemoveAll(dir)
	if err == nil {
		return
	}
	go func() {
		for wait := 100 * time.Millisecond; wait < time.Minute; wait *= 2 {
			time.Sleep(wait)
			if err = os.RemoveAll(dir); err == nil {
				return
			}
		}
		log.Errorf("upcast:ffmpeg", "%s stays until the next start: %v", dir, err)
	}()
}
