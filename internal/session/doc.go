// Package session puts a server together: the library, what plays, the cast, subtitles and playlists.
//
// The Manager holds what all sessions share. A DesktopSession plays films, one at a time, and does what
// the keystone API asks of it (keystone.go). One without any client is always there.
package session
