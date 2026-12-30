package proxy

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/unclefroob/maraetai-service/internal/store"
	"github.com/unclefroob/maraetai-service/internal/subsonic"
)

const (
	mixCount     = 40
	mixSharedMax = 12
	mixDays      = 90
	mixPerArtist = 4
)

// mixHandlers serves two-person mixes. Nothing about anyone's listening is read
// or returned until both people have agreed.
type mixHandlers struct{ rec *recommender }

func (h *mixHandlers) fail(w http.ResponseWriter, q url.Values, what string, err error) {
	if errors.Is(err, store.ErrNoMix) {
		subsonic.WriteError(w, q, subsonic.ErrNotFound, "Mix not found")
		return
	}
	h.rec.log.Error("mix: "+what+" failed", "err", err)
	subsonic.WriteError(w, q, subsonic.ErrGeneric, "Something went wrong with this mix")
}

// view is a mix as user should see it, or false if they shouldn't: someone who
// declined doesn't see it again, and whoever asked isn't told.
func view(m store.Mix, user string) (subsonic.Mix, bool) {
	out := subsonic.Mix{ID: m.ID, Partner: m.Partner(user)}
	switch {
	case m.Status == store.MixAccepted:
		out.Status = "active"
	case m.SentBy(user):
		out.Status = "waiting"
	case m.Status == store.MixPending:
		out.Status = "invited"
	default:
		return out, false
	}
	return out, true
}

func (h *mixHandlers) list(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	mixes, err := h.rec.store.Mixes(r.Context(), user)
	if err != nil {
		h.fail(w, q, "list", err)
		return
	}
	var out []subsonic.Mix
	for _, m := range mixes {
		if v, ok := view(m, user); ok {
			out = append(out, v)
		}
	}
	subsonic.WriteMixes(w, q, out)
}

// invitable lists everyone else known to the service that user has no mix with.
// withInvites adds people whose invite is waiting for user's answer.
func (h *mixHandlers) invitable(ctx context.Context, user string, withInvites bool) ([]string, error) {
	known, err := h.rec.store.DistinctUsers(ctx)
	if err != nil {
		return nil, err
	}
	mixes, err := h.rec.store.Mixes(ctx, user)
	if err != nil {
		return nil, err
	}
	// The same person can appear under more than one capitalisation.
	skip := map[string]bool{"": true, strings.ToLower(user): true}
	for _, m := range mixes {
		if v, ok := view(m, user); ok && !(withInvites && v.Status == "invited") {
			skip[strings.ToLower(m.Partner(user))] = true
		}
	}
	var out []string
	for _, name := range known {
		key := strings.ToLower(name)
		if !skip[key] {
			skip[key] = true
			out = append(out, name)
		}
	}
	return out, nil
}

func (h *mixHandlers) people(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	names, err := h.invitable(r.Context(), user, false)
	if err != nil {
		h.fail(w, q, "people", err)
		return
	}
	people := make([]subsonic.MixPerson, len(names))
	for i, n := range names {
		people[i] = subsonic.MixPerson{Name: n}
	}
	subsonic.WriteMixPeople(w, q, people)
}

func (h *mixHandlers) create(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	// Their invite may have arrived after user opened the list. Asking them is a yes.
	names, err := h.invitable(r.Context(), user, true)
	if err != nil {
		h.fail(w, q, "people", err)
		return
	}
	for _, n := range names {
		if strings.EqualFold(n, q.Get("with")) {
			m, err := h.rec.store.Invite(r.Context(), user, n)
			if err != nil {
				h.fail(w, q, "invite", err)
				return
			}
			v, _ := view(m, user)
			subsonic.WriteMix(w, q, v)
			return
		}
	}
	subsonic.WriteError(w, q, subsonic.ErrNotFound, "You can't start a mix with that person")
}

func mixID(q url.Values) int64 {
	id, _ := strconv.ParseInt(q.Get("id"), 10, 64) // 0 matches no mix
	return id
}

func (h *mixHandlers) answer(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	accept, err := strconv.ParseBool(q.Get("accept"))
	if err != nil {
		subsonic.WriteError(w, q, subsonic.ErrRequiredParam, "Required parameter is missing")
		return
	}
	if err := h.rec.store.AnswerInvite(r.Context(), mixID(q), user, accept); err != nil {
		h.fail(w, q, "answer", err)
		return
	}
	subsonic.WriteOK(w, q)
}

func (h *mixHandlers) leave(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	if err := h.rec.store.EndMix(r.Context(), mixID(q), user); err != nil {
		h.fail(w, q, "leave", err)
		return
	}
	subsonic.WriteOK(w, q)
}

func (h *mixHandlers) get(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	m, err := h.rec.store.MixByID(r.Context(), mixID(q), user)
	if err == nil && m.Status != store.MixAccepted {
		err = store.ErrNoMix
	}
	if err != nil {
		h.fail(w, q, "get", err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), recBuildTimeout)
	defer cancel()
	day := h.rec.now().UTC().Truncate(24 * time.Hour)
	// Per viewer: the two may not have access to the same parts of the library.
	key := strings.Join([]string{"mix", strconv.FormatInt(m.ID, 10), strings.ToLower(user), day.Format("2006-01-02")}, "|")
	songs := h.rec.cached(key, 24*time.Hour, func() []subsonic.Child {
		return h.rec.stillInLibrary(ctx, authParams(q), h.songs(ctx, m, user, day))
	})
	v, _ := view(m, user)
	v.Song = songs
	subsonic.WriteMix(w, q, v)
}

// songs builds the day's mix. It is worked out from the pair, not from whoever is
// looking, and from plays up to the start of the day, so both get the same list.
func (h *mixHandlers) songs(ctx context.Context, m store.Mix, user string, day time.Time) []subsonic.Child {
	pair := [2]string{m.Inviter, m.Invitee}
	from := [2]string{"them", "me"}
	if m.SentBy(user) {
		from = [2]string{"me", "them"}
	}
	load := func(until time.Time) (ranked [2][]scoredSong) {
		for i, name := range pair {
			plays, err := h.rec.store.PlaysBetween(ctx, name, day.AddDate(0, 0, -mixDays), until)
			if err != nil {
				h.rec.log.Error("mix: plays failed", "err", err)
				continue
			}
			ranked[i] = rankSongs(plays, func(p store.Play) float64 { return recency(day, p.PlayedAt, 30) })
		}
		return ranked
	}
	ranked := load(day)
	if len(ranked[0]) == 0 || len(ranked[1]) == 0 {
		ranked = load(h.rec.now().Add(time.Minute)) // someone only started today
	}

	theirs := map[string]bool{}
	for _, s := range ranked[1] {
		theirs[s.Play.SongID] = true
	}
	pick := newPicker(mixPerArtist)
	for _, s := range ranked[0] {
		if len(pick.songs) >= mixSharedMax {
			break
		}
		if theirs[s.Play.SongID] {
			c := playChild(s.Play)
			c.From = "both"
			pick.add(c)
		}
	}
	// Then one from each in turn, so neither person's taste fills the list.
	both := map[string]bool{}
	for _, s := range ranked[0] {
		if theirs[s.Play.SongID] {
			both[s.Play.SongID] = true
		}
	}
	var next [2]int
	for side, stuck := 0, 0; len(pick.songs) < mixCount && stuck < 2; side = 1 - side {
		added := false
		for next[side] < len(ranked[side]) && !added {
			p := ranked[side][next[side]].Play
			next[side]++
			c := playChild(p)
			c.From = from[side]
			if both[p.SongID] {
				c.From = "both"
			}
			added = pick.add(c)
		}
		if added {
			stuck = 0
		} else {
			stuck++
		}
	}
	shuffle(pick.songs, seeded(strconv.FormatInt(m.ID, 10)+"|"+day.Format("2006-01-02")))
	return pick.songs
}
