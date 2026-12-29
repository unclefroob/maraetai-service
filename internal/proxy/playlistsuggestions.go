package proxy

import (
	"context"
	"hash/fnv"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/unclefroob/maraetai-service/internal/navidrome"
	"github.com/unclefroob/maraetai-service/internal/store"
	"github.com/unclefroob/maraetai-service/internal/subsonic"
)

const (
	psDefaultCount = 40
	psMaxCount     = 100
	psMaxPerArtist = 3
	psRecentDays   = 30
	psSessionDays  = 180
	psSessionGap   = 30 * time.Minute

	// How much each signal counts, on a common 0..1 scale.
	psWeightSimilar  = 1.0
	psWeightTogether = 0.8
	psWeightSame     = 0.55 // more by artists already in the playlist
	psWeightGenre    = 0.35
	psJitter         = 0.15 // keeps the order from being the same every day
)

// servePlaylistSuggestions handles getPlaylistSuggestions: songs that fit a
// playlist but aren't in it. An empty playlist gets recent listening instead.
func (h *recommender) servePlaylistSuggestions(w http.ResponseWriter, r *http.Request, q url.Values, user string) {
	id := q.Get("id")
	if id == "" {
		subsonic.WriteError(w, q, subsonic.ErrRequiredParam, "Required parameter is missing")
		return
	}
	count := clampInt(q.Get("count"), psDefaultCount, 1, psMaxCount)
	ctx, cancel := context.WithTimeout(r.Context(), recBuildTimeout)
	defer cancel()
	ap := authParams(q)

	entries, err := h.nd.GetPlaylistSongs(ctx, id, ap)
	if navidrome.IsNotFound(err) {
		subsonic.WriteError(w, q, subsonic.ErrNotFound, "Playlist not found")
		return
	}
	if err != nil {
		h.log.Error("playlistSuggestions: playlist lookup failed", "err", err)
		subsonic.WriteError(w, q, subsonic.ErrGeneric, "Could not load suggestions")
		return
	}

	now := h.now()
	if len(entries) == 0 {
		plays, err := h.store.PlaysBetween(ctx, user, now.AddDate(0, 0, -psRecentDays), now.Add(time.Minute))
		if err != nil {
			h.log.Error("playlistSuggestions: recent plays failed", "err", err)
		}
		pick := newPicker(psMaxPerArtist)
		for _, s := range rankSongs(plays, func(p store.Play) float64 { return recency(now, p.PlayedAt, 7) }) {
			if len(pick.songs) >= count {
				break
			}
			pick.add(playChild(s.Play))
		}
		subsonic.WritePlaylistSuggestions(w, q, subsonic.PlaylistSuggestions{
			Basis: "recent", Song: h.stillInLibrary(ctx, ap, pick.songs)})
		return
	}

	// Keyed on the playlist's contents, so editing it refreshes the suggestions.
	sum := fnv.New64a()
	for _, e := range entries {
		_, _ = sum.Write([]byte(e.ID + "\x00"))
	}
	key := strings.Join([]string{"playlist", strings.ToLower(user), id, strconv.FormatUint(sum.Sum64(), 36), now.UTC().Format("2006-01-02"), strconv.Itoa(count)}, "|")
	songs := h.cached(key, 24*time.Hour, func() []subsonic.Child {
		return h.suggestFor(ctx, ap, user, entries, count, seeded(key))
	})
	subsonic.WritePlaylistSuggestions(w, q, subsonic.PlaylistSuggestions{Basis: "playlist", Song: songs})
}

type candidate struct {
	song  subsonic.Child
	score float64
	best  float64
}

// suggestFor scores candidates from four places (similar artists, songs the user
// plays in the same sitting, more by the playlist's artists, and its genres) and
// adds the scores up, so a song that several of them point to comes first.
func (h *recommender) suggestFor(ctx context.Context, ap url.Values, user string, entries []navidrome.Song, count int, rng *rand.Rand) []subsonic.Child {
	artists, genres := playlistProfile(entries)
	inPlaylist := map[string]bool{}
	for _, a := range artists {
		inPlaylist[strings.ToLower(a.Name)] = true
	}

	pool := map[string]*candidate{}
	add := func(c subsonic.Child, score float64) {
		if c.ID == "" || score <= 0 {
			return
		}
		e := pool[c.ID]
		if e == nil {
			e = &candidate{song: c}
			pool[c.ID] = e
		}
		e.score += score
		if score > e.best {
			e.best, e.song.Reason = score, c.Reason
		}
	}
	// Popularity order within one artist only nudges the score.
	byRank := func(i int) float64 { return 1 - 0.05*float64(i) }

	similar := h.similarArtists(ctx, ap, artists, inPlaylist)
	names := make([]string, 0, len(similar)+recSimilarSeeds)
	for _, s := range similar {
		names = append(names, s.Name)
	}
	own := artists
	if len(own) > recSimilarSeeds {
		own = own[:recSimilarSeeds]
	}
	for _, a := range own {
		names = append(names, a.Name)
	}
	for i, songs := range h.topSongs(ctx, ap, names) {
		if i < len(similar) {
			s := similar[i]
			for rank, c := range toChildren(songs, "Similar to "+s.Seed) {
				add(c, psWeightSimilar*s.Score/similar[0].Score*byRank(rank))
			}
			continue
		}
		a := own[i-len(similar)]
		for rank, c := range toChildren(songs, "More from "+a.Name) {
			add(c, psWeightSame*a.Weight/own[0].Weight*byRank(rank))
		}
	}

	if len(genres) > 3 {
		genres = genres[:3]
	}
	byGenre := make([][]navidrome.Song, len(genres))
	eachLimited(len(genres), func(i int) {
		songs, err := h.nd.GetRandomSongsByGenre(ctx, genres[i].Name, count, ap)
		if err != nil {
			h.log.Warn("playlistSuggestions: genre lookup failed", "genre", genres[i].Name, "err", err)
			return
		}
		byGenre[i] = songs
	})
	for i, songs := range byGenre {
		for _, c := range toChildren(songs, "More "+genres[i].Name) {
			add(c, psWeightGenre*genres[i].Weight/genres[0].Weight)
		}
	}

	for _, s := range h.stillInLibraryScored(ctx, ap, h.playedTogether(ctx, user, entries, count)) {
		add(s.song, psWeightTogether*s.score)
	}

	ranked := make([]*candidate, 0, len(pool))
	for _, c := range pool {
		ranked = append(ranked, c)
	}
	sort.Slice(ranked, func(i, j int) bool { return ranked[i].song.ID < ranked[j].song.ID })
	for _, c := range ranked {
		c.score *= 1 + psJitter*(2*rng.Float64()-1)
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })

	pick := newPicker(psMaxPerArtist)
	for _, e := range entries {
		pick.exclude(e.ID, e.Artist, e.Title)
	}
	for _, c := range ranked {
		if len(pick.songs) >= count {
			break
		}
		pick.add(c.song)
	}
	return pick.songs
}

// playlistProfile returns the playlist's artists and genres by share of songs.
func playlistProfile(entries []navidrome.Song) (artists, genres []weightedArtist) {
	var a, g []scoredSong
	for _, e := range entries {
		a = append(a, scoredSong{Play: store.Play{Artist: e.Artist, ArtistID: e.ArtistID}, Score: 1})
		g = append(g, scoredSong{Play: store.Play{Artist: e.Genre}, Score: 1})
	}
	return rankArtists(a), rankArtists(g)
}

// playedTogether finds songs the user has played in the same sitting as songs in
// the playlist on at least two occasions, scored 0..1. It reads only the user's
// own plays: other people's listening stays theirs unless they agree to a mix.
func (h *recommender) playedTogether(ctx context.Context, user string, entries []navidrome.Song, limit int) []candidate {
	now := h.now()
	plays, err := h.store.PlaysBetween(ctx, user, now.AddDate(0, 0, -psSessionDays), now.Add(time.Minute))
	if err != nil {
		h.log.Error("playlistSuggestions: session plays failed", "err", err)
		return nil
	}
	in := map[string]bool{}
	for _, e := range entries {
		in[e.ID] = true
	}
	times := map[string]int{}
	play := map[string]store.Play{}
	for start := 0; start < len(plays); {
		end := start + 1 // plays are newest first
		for end < len(plays) && plays[end-1].PlayedAt.Sub(plays[end].PlayedAt) <= psSessionGap {
			end++
		}
		sitting := map[string]bool{}
		overlaps := false
		for _, p := range plays[start:end] {
			if in[p.SongID] {
				overlaps = true
			} else {
				sitting[p.SongID] = true
				play[p.SongID] = p
			}
		}
		if overlaps {
			for id := range sitting {
				times[id]++
			}
		}
		start = end
	}
	var out []candidate
	most := 0
	for id, n := range times {
		if n >= 2 {
			c := playChild(play[id])
			c.Reason = "Often played with these songs"
			out = append(out, candidate{song: c, score: float64(n)})
			most = max(most, n)
		}
	}
	for i := range out {
		out[i].score /= float64(most)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].score != out[j].score {
			return out[i].score > out[j].score
		}
		return out[i].song.ID < out[j].song.ID
	})
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

func (h *recommender) stillInLibraryScored(ctx context.Context, ap url.Values, in []candidate) []candidate {
	songs := make([]subsonic.Child, len(in))
	score := map[string]float64{}
	for i, c := range in {
		songs[i] = c.song
		score[c.song.ID] = c.score
	}
	var out []candidate
	for _, s := range h.stillInLibrary(ctx, ap, songs) {
		out = append(out, candidate{song: s, score: score[s.ID]})
	}
	return out
}
