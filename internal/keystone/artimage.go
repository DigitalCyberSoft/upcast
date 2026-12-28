package keystone

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png"
	"net/http"
	"strings"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// artWidths are the widths ?raw=1&w= accepts: a poster tile and a landscape
// episode tile at the TV's 1.5 device pixels per CSS pixel, and a full-width
// backdrop (shown behind a dark gradient, so not at full size). A fixed set, so one
// image has a few cacheable URLs and a caller cannot ask for arbitrary resizes.
var artWidths = map[string]int{"": 0, "300": 300, "540": 540, "1280": 1280}

// artMaxPixels bounds what scaleArt decodes: far above any poster or backdrop,
// far below what a hostile header could make the decoder allocate.
const artMaxPixels = 50_000_000

// artFor resolves one role's art for a library path, base64 as the hooks return
// it. settled is false when the ffmpeg frame stood in for a poster that may still
// be found, so a caller can cache that answer for less long.
//
// role "card" is the menu's tile in one request: the show's cover, else the
// title's own poster, else a frame of the video.
func (ks *KeystoneServer) artFor(role, path string) (art string, settled bool) {
	from := func(hook func(string) string) string {
		if hook == nil {
			return ""
		}
		return hook(path)
	}
	switch role {
	case "seriesPoster":
		return from(ks.SeriesPoster), true
	case "backdrop":
		return from(ks.Backdrop), true
	case "card":
		if a := from(ks.SeriesPoster); a != "" {
			return a, true
		}
	}
	if a := from(ks.Poster); a != "" {
		return a, true
	}
	return from(ks.Screenshot), false
}

// writeArtRaw answers /art?raw=1 with the image itself, scaled down to width when
// it is wider. The TV points an <img> straight at it: no base64, no JSON, and the
// decode happens off its main thread at the size it is drawn.
func writeArtRaw(w http.ResponseWriter, art string, width int, settled bool) error {
	b, err := base64.StdEncoding.DecodeString(art)
	if err != nil {
		return fmt.Errorf("art is not base64: %w", err)
	}
	if b, err = scaleArt(b, width); err != nil {
		return err
	}
	cache := "public, max-age=2592000, immutable" // a title's poster never changes
	if !settled {
		cache = "public, max-age=86400"
	}
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("Content-Type", http.DetectContentType(b))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(b)
	return nil
}

// scaleArt re-encodes an image to width pixels wide. One already that narrow, or
// in a format this build cannot decode (the browser may), is returned as it is.
func scaleArt(b []byte, width int) ([]byte, error) {
	if width <= 0 {
		return b, nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(b))
	if errors.Is(err, image.ErrFormat) {
		return b, nil
	}
	if err != nil {
		return nil, fmt.Errorf("art header: %w", err)
	}
	if cfg.Width <= width {
		return b, nil
	}
	if cfg.Width*cfg.Height > artMaxPixels {
		return nil, fmt.Errorf("art is %dx%d, over the size limit", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(b))
	if err != nil {
		return nil, fmt.Errorf("art decode: %w", err)
	}
	dst := image.NewRGBA(image.Rect(0, 0, width, max(1, cfg.Height*width/cfg.Width)))
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: 82}); err != nil {
		return nil, fmt.Errorf("art encode: %w", err)
	}
	return out.Bytes(), nil
}

// writeBody writes a text response, gzipped when the caller accepts it. The
// library list and the receiver patch are hundreds of KB that shrink to a quarter,
// and a TV fetches both over Wi-Fi.
func writeBody(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Add("Vary", "Accept-Encoding")
	if len(body) < 1400 || !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
		_, _ = w.Write(body)
		return
	}
	w.Header().Set("Content-Encoding", "gzip")
	gz := gzip.NewWriter(w)
	_, _ = gz.Write(body)
	_ = gz.Close()
}
