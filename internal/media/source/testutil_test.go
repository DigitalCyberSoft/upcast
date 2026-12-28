package source

import (
	"os"

	"github.com/DigitalCyberSoft/upcast/internal/media/probe"
)

// Aliases so tests read naturally.
type (
	probeStream = probe.Stream
	probePacket = probe.Packet
)

func probeFile(path string) (*probe.Result, error) {
	return probe.ProbeMedia(path, false)
}

func writeFile(path, content string) error {
	return os.WriteFile(path, []byte(content), 0o644)
}

func removeFile(path string) {
	os.Remove(path)
}
