package store

import (
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/DigitalCyberSoft/upcast/internal/log"
)

// Devices holds the paired devices, and for each a journal of what has changed in the library since
// it last asked. A device that needs a full refresh gets the whole library instead, so nothing is
// added to its journal.
type Devices struct {
	c       *Collection
	changes *Collection // the journals of all devices

	mu      sync.Mutex
	pending []DeviceChange // not in the journals yet
	timer   *time.Timer    // runs while some are pending
	closed  bool

	// subMu guards subs (a separate lock from mu so a flush holding mu can
	// notify subscribers without deadlock).
	subMu sync.Mutex
	subs  map[string]map[chan struct{}]struct{}
}

const (
	journalBatch = 50          // so many changes are written at once, without waiting for more
	journalWait  = time.Second // fewer wait so long, as changes tend to come together
)

// ChangeType is what happened to a file or folder of the library. MOVED and MODIFIED are
// the issue #38 additions: a rename/move (document is a MovedDoc) and an
// in-place content change (document is the full updated library doc).
type ChangeType string

const (
	ChangeTypeCreated          ChangeType = "CREATED"
	ChangeTypeDeleted          ChangeType = "DELETED"
	ChangeTypeDeletedDirectory ChangeType = "DELETED_DIRECTORY"
	ChangeTypeMoved            ChangeType = "MOVED"
	ChangeTypeModified         ChangeType = "MODIFIED"
)

// MovedDoc is the journal document for MOVED changes: the two paths of a
// rename/move plus the re-scraped document fields for the new path (the
// client re-keys its doc from OldPath to NewPath and refreshes the display
// fields in place - the server already re-scraped; only the client needs the
// result).
type MovedDoc struct {
	OldPath      string   `json:"oldPath"`
	NewPath      string   `json:"newPath"`
	Type         string   `json:"type,omitempty"`
	Series       string   `json:"series,omitempty"`
	Season       string   `json:"season,omitempty"`
	Episodes     []string `json:"episodes,omitempty"`
	AirDate      string   `json:"airDate,omitempty"`
	Part         string   `json:"part,omitempty"`
	Title        string   `json:"title,omitempty"`
	Subtitle     string   `json:"subtitle,omitempty"`
	Year         string   `json:"year,omitempty"`
	DateAdded    int64    `json:"dateAdded,omitempty"`
	DateModified int64    `json:"dateModified,omitempty"`
}

// Device is a paired device.
type Device struct {
	ID               int64  `json:"_id"`
	KeystoneID       string `json:"keystoneId"`
	TotalChangeCount int64  `json:"totalChangeCount"`
	NeedsRefresh     bool   `json:"needsRefresh"`
	DateAdded        int64  `json:"dateAdded"`
}

// DeviceChange is an entry of a journal.
type DeviceChange struct {
	ID          int64       `json:"_id"`
	KeystoneID  string      `json:"keystoneId"`
	ChangeType  string      `json:"changeType"`
	DateChanged int64       `json:"dateChanged"`
	Document    interface{} `json:"document"`
}

func NewDevices(devices, changes *Collection) *Devices {
	d := &Devices{c: devices, changes: changes, subs: map[string]map[chan struct{}]struct{}{}}
	// An earlier run can have left a huge journal.
	if err := d.capJournal(); err != nil {
		log.Errorf("upcast:store", "change journal: %v", err)
	}
	return d
}

// SubscribeChanges returns a channel that is notified (non-blocking, coalesced
// into one signal) whenever a flush adds journal entries for keystoneID - the
// live-delta push channel for the keystone /events SSE endpoint (issue #38).
// The returned func unsubscribes.
func (d *Devices) SubscribeChanges(keystoneID string) (<-chan struct{}, func()) {
	d.subMu.Lock()
	defer d.subMu.Unlock()
	if d.subs[keystoneID] == nil {
		d.subs[keystoneID] = map[chan struct{}]struct{}{}
	}
	ch := make(chan struct{}, 1)
	d.subs[keystoneID][ch] = struct{}{}
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			d.subMu.Lock()
			if m, ok := d.subs[keystoneID]; ok {
				delete(m, ch)
				if len(m) == 0 {
					delete(d.subs, keystoneID)
				}
			}
			d.subMu.Unlock()
		})
	}
}

// notifySubscribers signals every live /events subscriber of keystoneID that
// the journal gained entries. Non-blocking: a subscriber that cannot keep up
// falls back to its poll-driven /library sync.
func (d *Devices) notifySubscribers(keystoneID string) {
	d.subMu.Lock()
	defer d.subMu.Unlock()
	for ch := range d.subs[keystoneID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Close writes the changes that are still pending. Later ones are refused.
func (d *Devices) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.closed = true
	return d.write()
}

// AddDevice pairs a device. Re-pairing the
// same keystoneId UPDATES the existing record instead of inserting a
// duplicate: the PWA pairs on every boot, and a duplicate would shadow the
// journal (GetDevice reads the first record), stalling incremental syncs.
// Resetting needsRefresh=true also gives a reconnecting client a full-sync
// baseline - the same contract a fresh pair gets.
func (d *Devices) AddDevice(keystoneID string) error {
	_, err := d.c.Upsert(Query{"keystoneId": keystoneID}, Doc{
		"keystoneId":       keystoneID,
		"totalChangeCount": 0,
		"needsRefresh":     true,
		"dateAdded":        time.Now().UnixMilli(),
	})
	return err
}

// RemoveDevice unpairs a device and drops its journal.
func (d *Devices) RemoveDevice(keystoneID string) error {
	if _, err := d.c.Remove(Query{"keystoneId": keystoneID}); err != nil {
		return err
	}
	_, err := d.changes.RemoveAll(Query{"keystoneId": keystoneID})
	return err
}

// GetDevice returns a device; the bool is false when it is not paired.
func (d *Devices) GetDevice(keystoneID string) (Device, bool, error) {
	devs, err := d.find(Query{"keystoneId": keystoneID})
	if err != nil || len(devs) == 0 {
		return Device{}, false, err
	}
	return devs[0], true, nil
}

// GetAllDevices returns every paired device.
func (d *Devices) GetAllDevices() ([]Device, error) { return d.find(Query{}) }

func (d *Devices) find(q Query) ([]Device, error) {
	docs, err := d.c.Find(q)
	if err != nil {
		return nil, err
	}
	devs := make([]Device, len(docs))
	for i, doc := range docs {
		if err := fromDoc(doc, &devs[i]); err != nil {
			return nil, err
		}
	}
	return devs, nil
}

// AddChange puts a change in the journal of every device that keeps up by it, together with others
// that come soon after.
func (d *Devices) AddChange(chg DeviceChange) error {
	// Encoded here and not when it is written: the caller may go on changing the document, and one
	// that cannot be encoded would keep all the others from being written too.
	document, err := json.Marshal(chg.Document)
	if err != nil {
		return err
	}
	chg.Document = json.RawMessage(document)
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return errors.New("the change journal is closed")
	}
	d.pending = append(d.pending, chg)
	if len(d.pending) >= journalBatch {
		return d.write()
	}
	if d.timer == nil {
		d.timer = time.AfterFunc(journalWait, func() {
			if err := d.Flush(); err != nil { // they are still pending, and the next call returns it
				log.Errorf("upcast:store", "change journal: %v", err)
			}
		})
	}
	return nil
}

// AddMediaChange is AddChange for something that has just happened to document.
func (d *Devices) AddMediaChange(changeType ChangeType, document interface{}) error {
	return d.AddChange(DeviceChange{
		ChangeType:  string(changeType),
		DateChanged: time.Now().UnixMilli(),
		Document:    document,
	})
}

// Flush writes the changes that are still pending.
func (d *Devices) Flush() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.write()
}

// write puts the pending changes in the journals, with d.mu held. After an error they stay pending
// and all of them go in again the next time. A change that a device gets twice does no harm, but
// one that it does not get it never hears of.
func (d *Devices) write() error {
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	if len(d.pending) == 0 {
		return nil
	}
	devs, err := d.find(Query{"needsRefresh": false})
	if err != nil {
		return err
	}
	for _, dev := range devs {
		entries := make([]Doc, len(d.pending))
		for i, chg := range d.pending {
			entries[i] = Doc{
				"keystoneId":  dev.KeystoneID,
				"changeType":  chg.ChangeType,
				"dateChanged": chg.DateChanged,
				"document":    chg.Document,
			}
		}
		if _, err := d.changes.InsertAll(entries); err != nil {
			return err
		}
		if _, err := d.c.Inc(Query{"_id": dev.ID}, "totalChangeCount", float64(len(entries))); err != nil {
			return err
		}
		d.notifySubscribers(dev.KeystoneID)
	}
	d.pending = nil
	return d.capJournal()
}

// maxJournalEntries bounds the change-journal collection. A full rescan (or a
// client that stops acking) can grow it to tens of thousands of rows, and since
// every Count/Find/Remove on it runs under the one global store mutex, that
// stalls the whole server: /status once took 12 seconds. Past this the journal
// is cleared and every active device is marked needsRefresh, so each does one
// full library sync instead of an unbounded incremental delta.
const maxJournalEntries = 5000

// capJournal does that when it is time. The check is cheap: it counts keys and decodes nothing.
func (d *Devices) capJournal() error {
	n, err := d.changes.CountAll()
	if err != nil || n <= maxJournalEntries {
		return err
	}
	// The devices go first: should the server stop between the two, they still get everything.
	if _, err := d.c.UpdateAll(Query{"needsRefresh": false}, Doc{"needsRefresh": true}); err != nil {
		return err
	}
	_, err = d.changes.Clear()
	return err
}

// GetDeviceChanges returns the journal of a device, the oldest change first.
func (d *Devices) GetDeviceChanges(keystoneID string) ([]DeviceChange, error) {
	if err := d.Flush(); err != nil {
		return nil, err
	}
	// By _id too, as a file can go and come back within a millisecond.
	docs, err := d.changes.FindSorted(Query{"keystoneId": keystoneID}, []SortField{{Field: "dateChanged"}, {Field: "_id"}}, 0)
	if err != nil {
		return nil, err
	}
	out := make([]DeviceChange, len(docs))
	for i, doc := range docs {
		if err := fromDoc(doc, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// GetDeviceChangeCount returns how many changes the journal of a device has.
func (d *Devices) GetDeviceChangeCount(keystoneID string) (int, error) {
	if err := d.Flush(); err != nil {
		return 0, err
	}
	return d.changes.Count(Query{"keystoneId": keystoneID})
}

// ClearChanges removes entries by their _id, once a device has received them. It is one pass over
// the journal however many they are, see compiledQuery: the tens of thousands of a full rescan
// stalled the whole store when each of them was compared with each entry.
func (d *Devices) ClearChanges(ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	list := make([]interface{}, len(ids))
	for i, id := range ids {
		list[i] = id
	}
	_, err := d.changes.RemoveAll(Query{"_id": Doc{"$in": list}})
	return err
}

// SetDeviceNeedsRefresh says whether a device is to get the whole library instead of its journal.
func (d *Devices) SetDeviceNeedsRefresh(keystoneID string, v bool) error {
	_, err := d.c.Update(Query{"keystoneId": keystoneID}, Doc{"needsRefresh": v})
	return err
}

// SetDeviceTotalChangeCount sets the count of a device, which grows with every change it is sent.
func (d *Devices) SetDeviceTotalChangeCount(keystoneID string, n int64) error {
	_, err := d.c.Update(Query{"keystoneId": keystoneID}, Doc{"totalChangeCount": n})
	return err
}
