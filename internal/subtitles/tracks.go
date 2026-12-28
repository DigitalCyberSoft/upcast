package subtitles

import (
	"crypto/rand"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// Where a track comes from.
const (
	TrackTypeInternal = "internal" // inside the video file
	TrackTypeExternal = "external" // a file next to it, or picked by hand
	TrackTypeRemote   = "remote"   // found on OpenSubtitles, not downloaded
)

// Track is a subtitle track a title can be shown with.
type Track struct {
	Identifier  string `json:"identifier"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Language    string `json:"language"`
	Format      string `json:"format"`
	Track       string `json:"track"` // internal: the number in the video file; external: the path
	Supported   bool   `json:"supported"`
	URL         string `json:"url,omitempty"` // remote only, like all below

	Filename  string `json:"filename,omitempty"`
	VideoName string `json:"videoName,omitempty"`
	VideoType string `json:"videoType,omitempty"`
	Season    string `json:"season,omitempty"`
	Episode   string `json:"episode,omitempty"`
	MatchedBy string `json:"matchedBy,omitempty"`
}

// InternalTrack is a subtitle track of a video file.
type InternalTrack struct {
	Identifier string `json:"identifier"`
	Language   string `json:"language"`
	Format     string `json:"format"`
	Track      string `json:"track"`
	Supported  bool   `json:"supported"`
}

// RemoteSubtitle is one that OpenSubtitles offers.
type RemoteSubtitle struct {
	VideoName string
	Season    string
	Episode   string
	VideoType string
	VideoID   string
	MatchedBy string
	Format    string
	Language  string
	ID        string
	URL       string
	Filename  string
}

// TracksManager is the list of subtitle tracks of the loaded title, in the order they were added,
// and which of them is shown.
type TracksManager struct {
	mu       sync.Mutex
	list     []Track
	selected string // an identifier; it counts only while a track has it
	locked   bool

	onAdded, onRemoved, onSelected func(*Track)
}

func NewTracksManager() *TracksManager { return &TracksManager{} }

// SetTrackListeners sets who hears of changes, nil for nobody. selected gets nil when subtitles are
// turned off.
func (m *TracksManager) SetTrackListeners(added, removed, selected func(*Track)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onAdded, m.onRemoved, m.onSelected = added, removed, selected
}

// Lock keeps the list as it is until Unlock: changes in between are ignored.
func (m *TracksManager) Lock() { m.setLocked(true) }

func (m *TracksManager) Unlock() { m.setLocked(false) }

func (m *TracksManager) setLocked(on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.locked = on
}

// change runs f on the list, unless that is locked, and then tells the listeners what f says it
// removed and added. They are called without the lock, so they may ask for the list.
func (m *TracksManager) change(f func() (removed, added []Track)) {
	m.mu.Lock()
	if m.locked {
		m.mu.Unlock()
		return
	}
	removed, added := f()
	onRemoved, onAdded := m.onRemoved, m.onAdded
	m.mu.Unlock()
	tell(onRemoved, removed)
	tell(onAdded, added)
}

func tell(listener func(*Track), tracks []Track) {
	if listener == nil {
		return
	}
	for i := range tracks {
		listener(&tracks[i])
	}
}

// drop removes the tracks that match and returns them.
func (m *TracksManager) drop(match func(Track) bool) []Track {
	var gone, keep []Track
	for _, t := range m.list {
		if match(t) {
			gone = append(gone, t)
		} else {
			keep = append(keep, t)
		}
	}
	m.list = keep
	return gone
}

// SetMediaSource replaces the tracks of the previous video file by those of this one. A selected
// track stays so if the new file has one with its identifier: the same title loaded again.
func (m *TracksManager) SetMediaSource(internal []InternalTrack) {
	m.change(func() (removed, added []Track) {
		removed = m.drop(func(t Track) bool { return t.Type == TrackTypeInternal })
		for _, t := range internal {
			added = append(added, Track{Identifier: t.Identifier, Type: TrackTypeInternal, Language: t.Language, Format: t.Format, Track: t.Track, Supported: t.Supported})
		}
		m.list = append(m.list, added...)
		return removed, added
	})
}

// Reset removes all tracks but those of the video file.
func (m *TracksManager) Reset() {
	m.change(func() (removed, added []Track) {
		return m.drop(func(t Track) bool { return t.Type != TrackTypeInternal }), nil
	})
}

// AddTrack adds a track, in place of one that has the identifier already.
func (m *TracksManager) AddTrack(identifier string, t *Track) {
	if t == nil || identifier == "" {
		return
	}
	add := *t
	add.Identifier = identifier
	m.change(func() (removed, added []Track) {
		if i := m.index(identifier); i >= 0 {
			m.list[i] = add
		} else {
			m.list = append(m.list, add)
		}
		return nil, []Track{add}
	})
}

// AddExternalSubtitleFile adds a subtitle file, as one track for each of its languages, and returns
// the identifier of the first.
func (m *TracksManager) AddExternalSubtitleFile(path string) (string, error) {
	langs, err := GetLanguages(path)
	if err != nil {
		return "", err
	}
	format := GetFormatByFilename(path)
	first := ""
	for _, lang := range langs {
		id := rand.Text()
		if first == "" {
			first = id
		}
		m.AddTrack(id, &Track{Type: TrackTypeExternal, Description: filepath.Base(path), Language: lang, Format: string(format), Track: path, Supported: format != ""})
	}
	return first, nil
}

// AddRemoteTracks adds what a search on OpenSubtitles found.
func (m *TracksManager) AddRemoteTracks(remote []RemoteSubtitle) {
	for _, r := range remote {
		name := r.Filename
		if name == "" {
			name = r.VideoName
			if r.Season != "" && r.Episode != "" {
				name += " S" + r.Season + " E" + r.Episode
			}
		}
		m.AddTrack(rand.Text(), &Track{
			Type: TrackTypeRemote, Description: name, Language: r.Language, Format: r.Format, Supported: true, URL: r.URL,
			Filename: r.Filename, VideoName: r.VideoName, VideoType: r.VideoType, Season: r.Season, Episode: r.Episode, MatchedBy: r.MatchedBy,
		})
	}
}

// RemoveTrack removes a track, if there is one with the identifier.
func (m *TracksManager) RemoveTrack(identifier string) {
	m.change(func() (removed, added []Track) {
		return m.drop(func(t Track) bool { return t.Identifier == identifier }), nil
	})
}

// SelectTrack chooses the track to show, "" for none. An identifier that no track has changes
// nothing.
func (m *TracksManager) SelectTrack(identifier string) {
	m.mu.Lock()
	t := m.track(identifier)
	if m.locked || t == nil && identifier != "" {
		m.mu.Unlock()
		return
	}
	m.selected = identifier
	listener := m.onSelected
	m.mu.Unlock()
	if listener != nil {
		listener(t)
	}
}

// SelectFirst chooses a track when none is chosen: the first in the preferred language, or else the
// first there is.
func (m *TracksManager) SelectFirst(preferred string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.locked || m.track(m.selected) != nil {
		return
	}
	i := slices.IndexFunc(m.list, func(t Track) bool { return t.Supported && sameLanguage(t.Language, preferred) })
	if i < 0 {
		i = slices.IndexFunc(m.list, func(t Track) bool { return t.Supported })
	}
	if i >= 0 {
		m.selected = m.list[i].Identifier
	}
}

func (m *TracksManager) index(identifier string) int {
	return slices.IndexFunc(m.list, func(t Track) bool { return t.Identifier == identifier })
}

// track is a copy of a track, so that nobody changes the list by it; nil when there is none.
func (m *TracksManager) track(identifier string) *Track {
	if i := m.index(identifier); i >= 0 {
		t := m.list[i]
		return &t
	}
	return nil
}

// SelectedTrack is the track that is shown, nil for none.
func (m *TracksManager) SelectedTrack() *Track {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.track(m.selected)
}

// TrackByID is the track with the identifier, nil for none.
func (m *TracksManager) TrackByID(identifier string) *Track {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.track(identifier)
}

// Tracks lists all tracks.
func (m *TracksManager) Tracks() []Track {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.list)
}

// CastTrack is a subtitle track as the LOAD request of a cast takes it.
type CastTrack struct {
	TrackID          int    `json:"trackId"`
	Type             string `json:"type"` // "TEXT"
	TrackContentID   string `json:"trackContentId"`
	TrackContentType string `json:"trackContentType"` // "text/vtt"
	Subtype          string `json:"subtype"`          // "subtitles"
	Name             string `json:"name"`
	Language         string `json:"language"`
}

// CastTracks lists the tracks a cast can show. contentID gives the address of one, "" to leave it out.
func (m *TracksManager) CastTracks(contentID func(t *Track) string) []CastTrack {
	var out []CastTrack
	for _, t := range m.Tracks() {
		if !t.Supported || !Format(strings.ToLower(t.Format)).readable() {
			continue
		}
		url := contentID(&t)
		if url == "" {
			continue
		}
		lang := t.Language
		if lang == "" {
			lang = unknownLanguage
		}
		out = append(out, CastTrack{TrackID: len(out) + 1, Type: "TEXT", TrackContentID: url, TrackContentType: "text/vtt", Subtype: "subtitles", Name: t.Description, Language: lang})
	}
	return out
}
