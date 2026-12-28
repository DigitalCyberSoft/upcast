package store

// imagecache.go - the image cache: thumbnails that took ffmpeg to make, for
// recently watched, recent downloads, the library and the playlist. Records:
// {key, type, base64, expireTime}. The expireTime is 30 days on, but nothing
// expires so far: both checks below miss, see there.

import (
	"encoding/base64"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

const (
	imageCacheCollection = "image_cache"
	imageCacheTTL        = 30 * 24 * time.Hour
)

// ImageCache is a small store of images by key.
type ImageCache struct {
	coll *Collection
}

func (s *Store) ImageCache() *ImageCache {
	return &ImageCache{coll: s.Collection(imageCacheCollection)}
}

// Get returns (type, rawBytes, ok) for key.
func (ic *ImageCache) Get(key string) (string, []byte, bool) {
	if key == "" {
		return "", nil, false
	}
	doc, err := ic.coll.FindOne(Query{"key": key})
	if err != nil || doc == nil {
		return "", nil, false
	}
	// Always 0: the database gives numbers back as json.Number, not int64.
	exp, _ := doc["expireTime"].(int64)
	if exp > 0 && exp < time.Now().UnixMilli() {
		_, _ = ic.coll.Remove(Query{"key": key})
		return "", nil, false
	}
	b64, _ := doc["base64"].(string)
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", nil, false
	}
	typ, _ := doc["type"].(string)
	return typ, raw, true
}

// Set stores raw image bytes under key. The type is that of the image, like
// "jpeg".
func (ic *ImageCache) Set(key, typ string, data []byte) error {
	if key == "" {
		return nil
	}
	_, err := ic.coll.Upsert(Query{"key": key}, Doc{
		"key":        key,
		"type":       typ,
		"base64":     base64.StdEncoding.EncodeToString(data),
		"expireTime": time.Now().Add(imageCacheTTL).UnixMilli(),
	})
	return err
}

// Del removes a key.
func (ic *ImageCache) Del(key string) error {
	_, err := ic.coll.Remove(Query{"key": key})
	return err
}

// PurgeExpired is to remove expired records. Nothing calls it, and it finds none:
// a condition with an operator has to be a Doc, not a Query.
func (ic *ImageCache) PurgeExpired() {
	_, err := ic.coll.RemoveAll(Query{"expireTime": Query{"$lt": time.Now().UnixMilli()}})
	if err != nil {
		log.Errorf("upcast:store", "image cache purge: %v", err)
	}
}
