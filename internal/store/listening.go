package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Usernames are compared case-insensitively here. Navidrome accepts "Ryan" and
// "ryan" as the same login, and plays are stored under whatever was typed.

const playColumns = `song_id, played_at, client, title, artist, artist_id, album, album_id, cover_art, duration, suffix, content_type, bit_rate`

// PlaysBetween returns a user's individual listens in [since, until), newest
// first. Listens whose metadata lookup failed are left out: there is nothing to
// show for them.
func (s *Store) PlaysBetween(ctx context.Context, user string, since, until time.Time) ([]Play, error) {
	const q = `SELECT ` + playColumns + ` FROM plays
        WHERE lower(user) = ? AND played_at >= ? AND played_at < ? AND title <> ''
        ORDER BY played_at DESC, id DESC`
	rows, err := s.db.QueryContext(ctx, q, strings.ToLower(user), since.Unix(), until.Unix())
	if err != nil {
		return nil, fmt.Errorf("query plays between: %w", err)
	}
	defer rows.Close()
	var out []Play
	for rows.Next() {
		var p Play
		var ts int64
		if err := rows.Scan(&p.SongID, &ts, &p.Client, &p.Title, &p.Artist, &p.ArtistID, &p.Album, &p.AlbumID,
			&p.CoverArt, &p.Duration, &p.Suffix, &p.ContentType, &p.BitRate); err != nil {
			return nil, fmt.Errorf("scan plays between: %w", err)
		}
		p.User = user
		p.PlayedAt = time.Unix(ts, 0).UTC()
		out = append(out, p)
	}
	return out, rows.Err()
}
