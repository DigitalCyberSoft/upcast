package store

import (
	"fmt"
	"sync"
	"time"
)

// What PlaylistDB tells its subscribers, and what comes with it.
const (
	EventCreated = "CREATED" // the *Playlist
	EventUpdated = "UPDATED" // the *Playlist
	EventRemoved = "REMOVED" // its id, an int64
)

// firstPlaylist is the name of the playlist that is there before anybody makes one. The admin page
// goes on counting from it: its second one is "Playlist #2".
const firstPlaylist = "Playlist #1"

// Playlist is a playlist as it is stored and as clients get it. An item has an id, a path and a
// title, and whatever else a client puts there.
type Playlist struct {
	ID          int64  `json:"_id"`
	Name        string `json:"name"`
	DateCreated int64  `json:"dateCreated"`
	DateUpdated int64  `json:"dateUpdated"` // changed or opened: the last one is opened at the next start
	Items       []Doc  `json:"items"`
}

// PlaylistDB holds the playlists, which all sessions share.
type PlaylistDB struct {
	c         *Collection
	listeners listeners
	first     sync.Mutex // so that two sessions that find no playlist do not make one each
}

func NewPlaylistDB(c *Collection) *PlaylistDB { return &PlaylistDB{c: c} }

// Subscribe calls fn at each event of that name, until the function it returns is called.
func (p *PlaylistDB) Subscribe(event string, fn func(v interface{})) func() {
	return p.listeners.add(event, fn)
}

// sorted lists playlists in the order of a field, at most limit of them unless that is 0. There is
// always one to put titles in: when the last is gone an empty one is made, here and not where it
// was removed, so that nobody gets an empty list whatever happened in between.
func (p *PlaylistDB) sorted(by SortField, limit int) ([]Doc, error) {
	p.first.Lock()
	defer p.first.Unlock()
	docs, err := p.c.FindSorted(Query{}, []SortField{by}, limit)
	if err != nil || len(docs) > 0 {
		return docs, err
	}
	doc, err := p.insert(firstPlaylist)
	if err != nil {
		return nil, err
	}
	return []Doc{doc}, nil
}

func (p *PlaylistDB) insert(name string) (Doc, error) {
	now := time.Now().UnixMilli()
	return p.c.Insert(Doc{"name": name, "dateCreated": now, "dateUpdated": now, "items": []Doc{}})
}

// GetPlaylistList lists the _id and name of the playlists, the oldest first.
func (p *PlaylistDB) GetPlaylistList() ([]Doc, error) {
	docs, err := p.sorted(SortField{Field: "dateCreated"}, 0)
	if err != nil {
		return nil, err
	}
	list := make([]Doc, len(docs))
	for i, d := range docs {
		list[i] = Doc{"_id": d["_id"], "name": d["name"]}
	}
	return list, nil
}

// GetLastPlaylistId is the id of the playlist that was changed or opened last. As there always is
// one, the bool is false only along with an error.
func (p *PlaylistDB) GetLastPlaylistId() (int64, bool, error) {
	docs, err := p.sorted(SortField{Field: "dateUpdated", Desc: true}, 1)
	if err != nil {
		return 0, false, err
	}
	return docs[0].GetID(), true, nil
}

// GetPlaylistDetails opens a playlist, which makes it the last one used. The bool is false when
// there is none with that id.
func (p *PlaylistDB) GetPlaylistDetails(id int64) (*Playlist, bool, error) {
	n, err := p.c.Update(Query{"_id": id}, Doc{"dateUpdated": time.Now().UnixMilli()})
	if err != nil || n == 0 {
		return nil, false, err
	}
	doc, err := p.c.FindOne(Query{"_id": id})
	if err != nil || doc == nil {
		return nil, false, err
	}
	pl := &Playlist{}
	if err := fromDoc(doc, pl); err != nil {
		return nil, false, err
	}
	return pl, true, nil
}

// CommitPlaylist stores a playlist in place of the one that has its id.
func (p *PlaylistDB) CommitPlaylist(pl *Playlist) error {
	pl.DateUpdated = time.Now().UnixMilli()
	doc, err := toDoc(pl)
	if err != nil {
		return err
	}
	n, err := p.c.Update(Query{"_id": pl.ID}, doc)
	if err != nil {
		return err
	}
	if n == 0 { // another session removed it while this one had it on the screen
		return fmt.Errorf("there is no playlist %d", pl.ID)
	}
	p.listeners.tell(EventUpdated, pl)
	return nil
}

// CreatePlaylist adds an empty playlist.
func (p *PlaylistDB) CreatePlaylist(name string) (*Playlist, error) {
	doc, err := p.insert(name)
	if err != nil {
		return nil, err
	}
	pl := &Playlist{}
	if err := fromDoc(doc, pl); err != nil {
		return nil, err
	}
	p.listeners.tell(EventCreated, pl)
	return pl, nil
}

// RemovePlaylistById removes a playlist. One that is gone already is fine too.
func (p *PlaylistDB) RemovePlaylistById(id int64) error {
	if _, err := p.c.Remove(Query{"_id": id}); err != nil {
		return err
	}
	p.listeners.tell(EventRemoved, id)
	return nil
}
