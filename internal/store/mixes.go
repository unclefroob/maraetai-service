package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Mix states. A declined mix stays on record so the person who sent it goes on
// seeing "waiting" and is never told.
const (
	MixPending  = "pending"
	MixAccepted = "accepted"
	MixDeclined = "declined"
)

// pair_key is the two lower-cased names in alphabetical order, so two people can
// only ever have one mix between them, whoever asks first.
const mixSchema = `
CREATE TABLE IF NOT EXISTS mixes (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    pair_key   TEXT    NOT NULL UNIQUE,
    inviter    TEXT    NOT NULL,
    invitee    TEXT    NOT NULL,
    status     TEXT    NOT NULL,
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
);`

// ErrNoMix means there is no such mix, or it isn't this user's.
var ErrNoMix = errors.New("no such mix")

// Mix is a playlist shared by two people.
type Mix struct {
	ID      int64
	Inviter string
	Invitee string
	Status  string
}

// SentBy reports whether user sent the invite.
func (m Mix) SentBy(user string) bool { return strings.EqualFold(m.Inviter, user) }

// Partner is the other person, from user's side.
func (m Mix) Partner(user string) string {
	if m.SentBy(user) {
		return m.Invitee
	}
	return m.Inviter
}

func pairKey(a, b string) string {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if a > b {
		a, b = b, a
	}
	return a + "\x00" + b
}

// Invite asks invitee to make a mix. If invitee had already asked inviter, both
// have now said yes and the mix starts; asking twice changes nothing.
func (s *Store) Invite(ctx context.Context, inviter, invitee string) (Mix, error) {
	now := time.Now().Unix()
	const q = `INSERT INTO mixes (pair_key, inviter, invitee, status, created_at, updated_at)
        VALUES (?, ?, ?, 'pending', ?, ?)
        ON CONFLICT (pair_key) DO UPDATE SET status = 'accepted', updated_at = excluded.updated_at
        WHERE lower(mixes.invitee) = lower(excluded.inviter) AND mixes.status <> 'accepted'`
	key := pairKey(inviter, invitee)
	if _, err := s.db.ExecContext(ctx, q, key, inviter, invitee, now, now); err != nil {
		return Mix{}, fmt.Errorf("invite: %w", err)
	}
	return s.oneMix(ctx, `pair_key = ?`, key)
}

// MixByID returns a mix user is part of.
func (s *Store) MixByID(ctx context.Context, id int64, user string) (Mix, error) {
	u := strings.ToLower(user)
	return s.oneMix(ctx, `id = ? AND (lower(inviter) = ? OR lower(invitee) = ?)`, id, u, u)
}

func (s *Store) oneMix(ctx context.Context, where string, args ...any) (Mix, error) {
	var m Mix
	err := s.db.QueryRowContext(ctx, `SELECT id, inviter, invitee, status FROM mixes WHERE `+where, args...).
		Scan(&m.ID, &m.Inviter, &m.Invitee, &m.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return Mix{}, ErrNoMix
	}
	if err != nil {
		return Mix{}, fmt.Errorf("query mix: %w", err)
	}
	return m, nil
}

// Mixes returns every mix user is part of, newest first, declined ones included.
func (s *Store) Mixes(ctx context.Context, user string) ([]Mix, error) {
	u := strings.ToLower(user)
	rows, err := s.db.QueryContext(ctx, `SELECT id, inviter, invitee, status FROM mixes
        WHERE lower(inviter) = ? OR lower(invitee) = ? ORDER BY id DESC`, u, u)
	if err != nil {
		return nil, fmt.Errorf("query mixes: %w", err)
	}
	defer rows.Close()
	var out []Mix
	for rows.Next() {
		var m Mix
		if err := rows.Scan(&m.ID, &m.Inviter, &m.Invitee, &m.Status); err != nil {
			return nil, fmt.Errorf("scan mixes: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// AnswerInvite accepts or declines a pending invite. Only the person who was
// asked can answer it.
func (s *Store) AnswerInvite(ctx context.Context, id int64, user string, accept bool) error {
	status := MixDeclined
	if accept {
		status = MixAccepted
	}
	res, err := s.db.ExecContext(ctx, `UPDATE mixes SET status = ?, updated_at = ?
        WHERE id = ? AND lower(invitee) = ? AND status = 'pending'`, status, time.Now().Unix(), id, strings.ToLower(user))
	return changedOne(res, err, "answer invite")
}

// EndMix removes a mix for both people. Either can leave an accepted one; only
// the sender can withdraw an unanswered (or quietly declined) invite.
func (s *Store) EndMix(ctx context.Context, id int64, user string) error {
	u := strings.ToLower(user)
	res, err := s.db.ExecContext(ctx, `DELETE FROM mixes
        WHERE id = ? AND (lower(inviter) = ? OR (lower(invitee) = ? AND status = 'accepted'))`, id, u, u)
	return changedOne(res, err, "end mix")
}

func changedOne(res sql.Result, err error, what string) error {
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if n == 0 {
		return ErrNoMix
	}
	return nil
}
