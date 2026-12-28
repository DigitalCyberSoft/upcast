package session

// torrents.go adapts the torrent engine (internal/torrent, build-tagged,
// issue #42) to the keystone TorrentController interface, mirroring the
// other keystone adapters (ksLibrary, ksDevices) in this package. The
// manager wires it only when the engine was constructed; the default build
// never compiles engine code.

import (
	"net/http"

	"github.com/DigitalCyberSoft/upcast/internal/keystone"
	"github.com/DigitalCyberSoft/upcast/internal/torrent"
)

// ksTorrents adapts torrent.Manager to keystone.TorrentController.
type ksTorrents struct{ m torrent.Manager }

func (k *ksTorrents) AddMagnet(magnet string) (keystone.TorrentDoc, error) {
	it, err := k.m.AddMagnet(magnet)
	return toTorrentDoc(it), err
}

func (k *ksTorrents) AddTorrentFile(fileName string, data []byte) (keystone.TorrentDoc, error) {
	it, err := k.m.AddTorrentFile(fileName, data)
	return toTorrentDoc(it), err
}

func (k *ksTorrents) List() []keystone.TorrentDoc {
	items := k.m.List()
	docs := make([]keystone.TorrentDoc, 0, len(items))
	for _, it := range items {
		docs = append(docs, toTorrentDoc(it))
	}
	return docs
}

func (k *ksTorrents) Remove(id string, deleteData bool) error {
	return k.m.Remove(id, deleteData)
}

func (k *ksTorrents) ServeMedia(w http.ResponseWriter, r *http.Request, id string) {
	k.m.ServeMedia(w, r, id)
}

// toTorrentDoc maps the engine's per-item state onto the additive keystone
// document shape.
func toTorrentDoc(it torrent.Item) keystone.TorrentDoc {
	return keystone.TorrentDoc{
		ID:                 it.ID,
		InfoHash:           it.InfoHash,
		Name:               it.Name,
		State:              it.State,
		SizeBytes:          it.SizeBytes,
		Progress:           it.ProgressPct,
		RateBps:            it.RateBps,
		ETASeconds:         it.ETASeconds,
		ETACompleteSeconds: it.ETACompleteSeconds,
		Readiness:          it.ReadinessPct,
		Streamable:         it.Streamable,
		Error:              it.Error,
	}
}
