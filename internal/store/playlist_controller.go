package store

import (
	"maps"
	"os"
	"slices"
	"sync"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// The repeat modes, as the setting stores them.
const (
	repeatOff = "off"
	repeatAll = "on"
	repeatOne = "one"
)

// PlaylistController is what a session plays from: the playlist that is open, which of its titles
// is playing, and what comes before and after that. What another session does to a playlist reaches
// it through the events of PlaylistDB.
type PlaylistController struct {
	db          *PlaylistDB
	settings    *Settings
	unsubscribe []func()

	mu       sync.Mutex
	open     *Playlist // nil when none could be read; never changed in place, as others hold it too
	selected string    // the id of the title that is playing, "" for none
	repeat   string

	onUpdated func(playlist *Playlist, selectedID, repeatMode string)
	onList    func(list []Doc)
	onRemoved func()
}

// NewPlaylistController opens the playlist that was used last.
func NewPlaylistController(db *PlaylistDB, settings *Settings) *PlaylistController {
	p := &PlaylistController{db: db, settings: settings, repeat: repeatOff}
	mode, err := settings.Get(KeyPlaylistRepeatMode)
	if err != nil {
		p.failed("read the repeat mode", err)
	} else if s, ok := mode.(string); ok {
		p.repeat = s
	}
	p.unsubscribe = []func(){
		db.Subscribe(EventCreated, func(interface{}) { p.sendList() }),
		db.Subscribe(EventUpdated, func(v interface{}) { p.changed(v.(*Playlist)) }),
		db.Subscribe(EventRemoved, func(v interface{}) { p.removed(v.(int64)) }),
	}
	if err := p.openLast(); err != nil {
		p.failed("open the last playlist", err)
	}
	return p
}

// Close stops following the playlists.
func (p *PlaylistController) Close() {
	for _, f := range p.unsubscribe {
		f()
	}
}

// failed is for an error that has nobody to go to: at the start, and in an event of PlaylistDB.
func (p *PlaylistController) failed(doing string, err error) {
	log.Errorf("upcast:store", "playlists: could not %s: %v", doing, err)
}

// OnPlaylistUpdated sets who hears what is open, at every change of that and of the selection.
func (p *PlaylistController) OnPlaylistUpdated(fn func(playlist *Playlist, selectedID, repeatMode string)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onUpdated = fn
}

// OnPlaylistListUpdated sets who hears of playlists that came, went or changed.
func (p *PlaylistController) OnPlaylistListUpdated(fn func(list []Doc)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onList = fn
}

// OnSelectedItemRemoved sets who hears that the title that is playing has left the open playlist.
func (p *PlaylistController) OnSelectedItemRemoved(fn func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.onRemoved = fn
}

// Current is the open playlist, the id of the title that is playing, and the repeat mode.
func (p *PlaylistController) Current() (*Playlist, string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open, p.selected, p.repeat
}

// ChangePlaylist opens a playlist, and with that nothing of it is playing. Without one of that id
// the last one used opens: another session may just have removed it.
func (p *PlaylistController) ChangePlaylist(id int64) error {
	for {
		pl, found, err := p.db.GetPlaylistDetails(id)
		if err != nil {
			return err
		}
		if found {
			p.mu.Lock()
			stopped := p.replace(pl, false)
			p.mu.Unlock()
			p.send(stopped)
			return nil
		}
		if id, _, err = p.db.GetLastPlaylistId(); err != nil {
			return err
		}
	}
}

func (p *PlaylistController) openLast() error {
	id, _, err := p.db.GetLastPlaylistId()
	if err != nil {
		return err
	}
	return p.ChangePlaylist(id)
}

// replace puts pl in place of the open playlist, with p.mu held. What is playing goes on when keep
// says so and pl has it; stopped is true when it does not.
func (p *PlaylistController) replace(pl *Playlist, keep bool) (stopped bool) {
	p.open = pl
	if p.selected == "" || keep && pl.index(p.selected) >= 0 {
		return false
	}
	p.selected = ""
	return true
}

// send tells the listeners what is open now, and first that the title that was playing is gone.
func (p *PlaylistController) send(stopped bool) {
	p.mu.Lock()
	onRemoved := p.onRemoved
	p.mu.Unlock()
	if stopped && onRemoved != nil {
		onRemoved()
	}
	p.publish()
}

// InitializePlaylist tells the listener what is open once more, for a page that has just loaded.
func (p *PlaylistController) InitializePlaylist() { p.publish() }

func (p *PlaylistController) publish() {
	open, _, _ := p.Current()
	checked := open.checked() // reads the disk, so without the lock: /status asks for Current
	p.mu.Lock()
	if p.open == open { // otherwise another change is newer, and is sent here
		p.open = checked
	}
	open, selected, repeat, onUpdated := p.open, p.selected, p.repeat, p.onUpdated
	p.mu.Unlock()
	if onUpdated != nil {
		onUpdated(open, selected, repeat)
	}
}

// CreatePlaylist adds a playlist and opens it.
func (p *PlaylistController) CreatePlaylist(name string) (*Playlist, error) {
	pl, err := p.db.CreatePlaylist(name)
	if err != nil {
		return nil, err
	}
	return pl, p.ChangePlaylist(pl.ID)
}

// UpdatePlaylist stores a playlist with other titles, or another name.
func (p *PlaylistController) UpdatePlaylist(pl *Playlist) error { return p.db.CommitPlaylist(pl) }

// RemovePlaylist removes a playlist. When it is the open one, the last one used before it opens.
func (p *PlaylistController) RemovePlaylist(id int64) error { return p.db.RemovePlaylistById(id) }

// ChangeRepeatMode sets the mode, for the next start too.
func (p *PlaylistController) ChangeRepeatMode(mode string) error {
	if err := p.settings.Set(KeyPlaylistRepeatMode, mode); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.repeat = mode
	return nil
}

// SetSelected says which title is playing, "" for none.
func (p *PlaylistController) SetSelected(itemID string) {
	p.mu.Lock()
	p.selected = itemID
	p.mu.Unlock()
	p.publish()
}

// GetCurrentItem is the title that is playing.
func (p *PlaylistController) GetCurrentItem() (Doc, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.beside(0)
}

// GetNextItem is what plays after it. In the mode that repeats one title that is the same again,
// unless skip asks for another.
func (p *PlaylistController) GetNextItem(skip bool) (Doc, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.repeat == repeatOne && !skip {
		return p.beside(0)
	}
	return p.beside(1)
}

// GetPreviousItem is the title before it.
func (p *PlaylistController) GetPreviousItem() (Doc, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.beside(-1)
}

// beside is the title so many places after the one that is playing, with p.mu held. Only in the
// mode that repeats the playlist does the first come after the last.
func (p *PlaylistController) beside(places int) (Doc, bool) {
	if p.open == nil || p.selected == "" {
		return nil, false
	}
	items := p.open.Items
	i := p.open.index(p.selected)
	if i < 0 {
		return nil, false
	}
	i += places
	if p.repeat == repeatAll {
		i = (i + len(items)) % len(items)
	}
	if i < 0 || i >= len(items) {
		return nil, false
	}
	return items[i], true
}

// changed is called when any session has stored a playlist.
func (p *PlaylistController) changed(pl *Playlist) {
	p.mu.Lock()
	if p.open == nil || p.open.ID != pl.ID {
		p.mu.Unlock()
		p.sendList()
		return
	}
	stopped := p.replace(pl, true)
	p.mu.Unlock()
	p.send(stopped) // and no list, though the name may be new: TestPlaylistRPCEvents counts on that
}

// removed is called when any session has removed a playlist.
func (p *PlaylistController) removed(id int64) {
	if open, _, _ := p.Current(); open != nil && open.ID == id {
		if err := p.openLast(); err != nil {
			p.failed("open the last playlist", err)
		}
	}
	p.sendList()
}

func (p *PlaylistController) sendList() {
	list, err := p.db.GetPlaylistList()
	if err != nil {
		p.failed("list them", err)
		return
	}
	p.mu.Lock()
	onList := p.onList
	p.mu.Unlock()
	if onList != nil {
		onList(list)
	}
}

func (pl *Playlist) index(itemID string) int {
	return slices.IndexFunc(pl.Items, func(item Doc) bool { return item.GetString("id") == itemID })
}

// checked is a copy in which each item says whether its file is there now.
func (pl *Playlist) checked() *Playlist {
	if pl == nil {
		return nil
	}
	c := *pl
	c.Items = slices.Clone(pl.Items)
	for i, item := range c.Items {
		_, err := os.Stat(item.GetString("path"))
		c.Items[i] = Doc{}
		maps.Copy(c.Items[i], item)
		c.Items[i]["exists"] = err == nil
	}
	return &c
}
