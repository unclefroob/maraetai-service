package proxy

import (
	"context"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/unclefroob/maraetai-service/internal/store"
	"github.com/unclefroob/maraetai-service/internal/subsonic"
)

const (
	dlDefaultCount = 25
	dlMaxCount     = 60
	dlRecentDays   = 14 // "what you're into"
	dlKnownDays    = 90 // heard within this counts as not new
	dlMinSongs     = 8  // fewer different songs lately than this: no daylist
	dlMaxPerArtist = 3
	dlIntoShare    = 60 // percent
	dlSamePart     = 2.0
)

// dayPart is one stretch of the listener's day. The boundaries match the apps'
// "Good morning / afternoon / evening" greeting.
type dayPart struct {
	Part  string
	Day   time.Time // the day it is named after
	Until time.Time
}

func dayPartAt(t time.Time) dayPart {
	at := func(d time.Time, hour int) time.Time {
		return time.Date(d.Year(), d.Month(), d.Day(), hour, 0, 0, 0, d.Location())
	}
	switch h := t.Hour(); {
	case h < 5: // still last night
		return dayPart{"evening", t.AddDate(0, 0, -1), at(t, 5)}
	case h < 12:
		return dayPart{"morning", t, at(t, 12)}
	case h < 17:
		return dayPart{"afternoon", t, at(t, 17)}
	default:
		return dayPart{"evening", t, at(t.AddDate(0, 0, 1), 5)}
	}
}

// serveDaylist handles getDaylist: songs from the last couple of weeks, leaning
// on what is usually played at this time of day, plus some that are new to the
// listener. tz is the listener's offset from UTC in minutes.
func (h *recommender) serveDaylist(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	count := clampInt(q.Get("count"), dlDefaultCount, 5, dlMaxCount)
	tz := clampInt(q.Get("tz"), 0, -14*60, 14*60)
	now := h.now().In(time.FixedZone("listener", tz*60))
	dp := dayPartAt(now)
	id := dp.Day.Format("2006-01-02") + "-" + dp.Part

	ctx, cancel := context.WithTimeout(r.Context(), recBuildTimeout)
	defer cancel()
	key := strings.Join([]string{"daylist", strings.ToLower(user), id, strconv.Itoa(tz), strconv.Itoa(count)}, "|")
	songs := h.cached(key, dp.Until.Sub(now), func() []subsonic.Child {
		return h.buildDaylist(ctx, authParams(q), user, now, dp, count, seeded(key))
	})
	subsonic.WriteDaylist(w, q, subsonic.Daylist{
		ID: id, Name: dp.Day.Weekday().String() + " " + dp.Part, Part: dp.Part,
		ValidUntil: dp.Until.Unix(), Song: songs,
	})
}

func (h *recommender) buildDaylist(ctx context.Context, ap url.Values, user string, now time.Time, dp dayPart, count int, rng *rand.Rand) []subsonic.Child {
	known, err := h.store.PlaysBetween(ctx, user, now.AddDate(0, 0, -dlKnownDays), now.Add(time.Minute))
	if err != nil {
		h.log.Error("daylist: plays failed", "err", err)
		return nil
	}
	since := now.AddDate(0, 0, -dlRecentDays)
	var recent []store.Play
	for _, p := range known {
		if !p.PlayedAt.Before(since) {
			recent = append(recent, p)
		}
	}
	ranked := rankSongs(recent, func(p store.Play) float64 {
		s := recency(now, p.PlayedAt, 5)
		if dayPartAt(p.PlayedAt.In(now.Location())).Part == dp.Part {
			s *= dlSamePart
		}
		return s
	})
	if len(ranked) < dlMinSongs {
		return nil
	}

	// What you're into.
	want := count * dlIntoShare / 100
	into := newPicker(dlMaxPerArtist)
	for _, s := range ranked {
		if len(into.songs) >= want {
			break
		}
		into.add(playChild(s.Play))
	}
	intoSongs := h.stillInLibrary(ctx, ap, into.songs)
	rng.Shuffle(len(intoSongs), func(i, j int) { intoSongs[i], intoSongs[j] = intoSongs[j], intoSongs[i] })

	// New for you: similar artists first, then unheard songs by artists they play.
	artists := rankArtists(ranked)
	knownArtists := map[string]bool{}
	fresh := newPicker(2)
	for _, p := range known {
		knownArtists[strings.ToLower(p.Artist)] = true
		fresh.exclude(p.SongID, p.Artist, p.Title)
	}
	need := count - len(intoSongs)
	similar := h.similarArtists(ctx, ap, artists, knownArtists)
	names := make([]string, len(similar))
	for i, s := range similar {
		names[i] = s.Name
	}
	var fromSimilar []subsonic.Child
	for i, songs := range h.topSongs(ctx, ap, names) {
		fromSimilar = append(fromSimilar, toChildren(songs, "Similar to "+similar[i].Seed)...)
	}
	shuffle(fromSimilar, rng)
	takeInto(fresh, fromSimilar, need)

	if len(fresh.songs) < need {
		if len(artists) > recSimilarSeeds {
			artists = artists[:recSimilarSeeds]
		}
		names = names[:0]
		for _, a := range artists {
			names = append(names, a.Name)
		}
		var unheard []subsonic.Child
		for i, songs := range h.topSongs(ctx, ap, names) {
			unheard = append(unheard, toChildren(songs, "Because you play "+names[i])...)
		}
		shuffle(unheard, rng)
		takeInto(fresh, unheard, need)
	}

	// Without outside data about artists (Last.fm not set up, say) neither of those
	// finds anything, so fall back to unheard songs in the same genres.
	if len(fresh.songs) < need {
		var tagged []scoredSong
		for _, s := range intoSongs {
			tagged = append(tagged, scoredSong{Play: store.Play{Artist: s.Genre}, Score: 1})
		}
		genres := rankArtists(tagged)
		var unheard []subsonic.Child
		for i, songs := range h.randomByGenre(ctx, ap, genres, count) {
			unheard = append(unheard, toChildren(songs, "More "+genres[i].Name)...)
		}
		shuffle(unheard, rng)
		takeInto(fresh, unheard, need)
	}
	return append(intoSongs, fresh.songs...)
}

func takeInto(p *picker, from []subsonic.Child, want int) {
	for _, c := range from {
		if len(p.songs) >= want {
			return
		}
		p.add(c)
	}
}
