package store

import "errors"

// Store is the database of the server, with a typed store for each kind of data
// in it.
type Store struct {
	db            *DB
	settings      *Settings
	progress      *Progress
	devices       *Devices
	authkeys      *AuthKeys
	playlist      *PlaylistDB
	library       *Library
	episodeTitles *EpisodeTitles
}

// Collection names (bbolt buckets).
const (
	CollSettings    = "settings"
	CollProgress    = "progress"
	CollDevices     = "devices"
	CollChanges     = "device_changes"
	CollPlaylists   = "playlists"
	CollEpisodes    = "library_episodes"
	CollMovies      = "library_movies"
	CollSubtitles   = "library_subtitles"
	CollHidden      = "library_hidden"
	CollEpTitles    = "episode_titles"
	CollFSScanDirs  = "fs_dirs"
	CollFSScanFiles = "fs_files"
	// CollAuthKeys holds the keystone authorization keys (issue #39): opaque
	// hashed tokens that authorize a trusted remote client to make changes.
	CollAuthKeys = "auth_keys"
	// CollResolvedMeta is the resolved-metadata cache (issue #37): one record
	// per media path holding the token-stripped / provider-resolved display
	// fields, keyed like the file-duration cache by path + mtime + size.
	CollResolvedMeta = "resolved_metadata"
	// CollTorrents persists the set of added torrents (issue #42 milestone 2):
	// one record per managed torrent (infohash + source magnet / bencoded
	// metainfo + display name) so the build-tagged engine can re-add and
	// fast-resume them after a restart. Written only by the opt-in, build-
	// flag-gated torrent module; the core build never touches it.
	CollTorrents = "torrents"
)

// Open opens the store under dataDir (created if missing).
func Open(dataDir string) (*Store, error) {
	db, err := openDB(dataDir)
	if err != nil {
		return nil, err
	}
	return &Store{
		db:       db,
		settings: NewSettings(db.Collection(CollSettings)),
		progress: NewProgress(db.Collection(CollProgress)),
		devices:  NewDevices(db.Collection(CollDevices), db.Collection(CollChanges)),
		authkeys: NewAuthKeys(db.Collection(CollAuthKeys)),
		playlist: NewPlaylistDB(db.Collection(CollPlaylists)),
		library: NewLibrary(
			db.Collection(CollEpisodes),
			db.Collection(CollMovies),
			db.Collection(CollSubtitles),
			db.Collection(CollHidden),
		),
		episodeTitles: NewEpisodeTitles(db.Collection(CollEpTitles)),
	}, nil
}

// OpenDB opens just the underlying bbolt DB.
func OpenDB(dataDir string) (*DB, error) {
	return openDB(dataDir)
}

// Close flushes pending device changes and closes the database.
func (s *Store) Close() error {
	return errors.Join(s.devices.Close(), s.db.Close())
}

// DBPath returns the underlying database file path.
func (s *Store) DBPath() string { return s.db.Path() }

// Settings returns the settings store.
func (s *Store) Settings() *Settings { return s.settings }

// Progress returns the last-playback-position store.
func (s *Store) Progress() *Progress { return s.progress }

// Devices returns the pairing + change-journal store.
func (s *Store) Devices() *Devices { return s.devices }

// AuthKeys returns the authorization-key store (issue #39) - opaque,
// revocable, hashed keys that authorize a trusted remote client to make
// mutating changes.
func (s *Store) AuthKeys() *AuthKeys { return s.authkeys }

// Playlists returns the playlist store.
func (s *Store) Playlists() *PlaylistDB { return s.playlist }

// Library returns the library database.
func (s *Store) Library() *Library { return s.library }

// EpisodeTitles returns the resolved-episode-title cache (issue #35; written
// only by the opt-in metadata enrichment).
func (s *Store) EpisodeTitles() *EpisodeTitles { return s.episodeTitles }

// ScannerCollections returns the collections of the library scanner: watched
// folders and known files.
func (s *Store) ScannerCollections() (dirs, files *Collection) {
	return s.db.Collection(CollFSScanDirs), s.db.Collection(CollFSScanFiles)
}

// Collection returns an arbitrary named collection (for integrations that
// need direct access).
func (s *Store) Collection(name string) *Collection { return s.db.Collection(name) }
