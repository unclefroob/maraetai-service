package proxy

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/unclefroob/maraetai-service/internal/auth"
	"github.com/unclefroob/maraetai-service/internal/navidrome"
	"github.com/unclefroob/maraetai-service/internal/store"
	"github.com/unclefroob/maraetai-service/internal/subsonic"
)

const (
	recConcurrency    = 8
	recBuildTimeout   = 20 * time.Second
	recCacheEntries   = 256
	recSimilarSeeds   = 6  // artists we look for similar artists to
	recSimilarPerSeed = 20 // similar artists asked for per seed
	recSimilarKept    = 12 // best similar artists whose songs we fetch
	recTopSongs       = 8
)

// recommender holds what the playlist suggestions, the daylist and mixes share:
// the play store, the library, and a small cache of built lists.
type recommender struct {
	store *store.Store
	nd    *navidrome.Client
	log   *slog.Logger
	now   func() time.Time

	mu    sync.Mutex
	cache map[string]cachedSongs
}

type cachedSongs struct {
	songs   []subsonic.Child
	expires time.Time
}

func newRecommender(st *store.Store, nd *navidrome.Client, log *slog.Logger) *recommender {
	return &recommender{store: st, nd: nd, log: log, now: time.Now, cache: map[string]cachedSongs{}}
}

// registerRecommendations mounts the endpoints, each with and without ".view".
func registerRecommendations(mux *http.ServeMux, rec *recommender, v *auth.Validator) {
	mix := &mixHandlers{rec: rec}
	for name, fn := range map[string]userHandlerFunc{
		"getPlaylistSuggestions": rec.servePlaylistSuggestions,
		"getDaylist":             rec.serveDaylist,
		"getMixPeople":           mix.people,
		"getMixes":               mix.list,
		"getMix":                 mix.get,
		"createMix":              mix.create,
		"answerMix":              mix.answer,
		"leaveMix":               mix.leave,
	} {
		h := withUser(v, rec.log, name, fn)
		mux.Handle("/rest/"+name, h)
		mux.Handle("/rest/"+name+".view", h)
	}
}

type userHandlerFunc func(w http.ResponseWriter, r *http.Request, q url.Values, user string)

// withUser checks the caller's credentials and hands their username on.
func withUser(v *auth.Validator, log *slog.Logger, name string, next userHandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		user, err := v.Validate(r.Context(), q)
		switch {
		case errors.Is(err, auth.ErrMissingParams):
			subsonic.WriteError(w, q, subsonic.ErrRequiredParam, "Required parameter is missing")
		case errors.Is(err, auth.ErrUnauthorized):
			subsonic.WriteError(w, q, subsonic.ErrWrongCredentials, "Wrong username or password")
		case err != nil:
			log.Error(name+": auth validation failed", "err", err)
			subsonic.WriteError(w, q, subsonic.ErrGeneric, "Authentication unavailable")
		default:
			next(w, r, q, user)
		}
	})
}

// cached returns the list under key, building it when missing or expired. Empty
// lists aren't kept, so a failed lookup is retried rather than remembered.
func (h *recommender) cached(key string, ttl time.Duration, build func() []subsonic.Child) []subsonic.Child {
	now := h.now()
	h.mu.Lock()
	c, ok := h.cache[key]
	h.mu.Unlock()
	if ok && now.Before(c.expires) {
		return c.songs
	}
	songs := build()
	if len(songs) == 0 {
		return songs
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.cache) >= recCacheEntries {
		h.cache = map[string]cachedSongs{}
	}
	h.cache[key] = cachedSongs{songs: songs, expires: now.Add(ttl)}
	return songs
}

// eachLimited runs fn for 0..n-1 with bounded concurrency and waits for all.
func eachLimited(n int, fn func(i int)) {
	sem := make(chan struct{}, recConcurrency)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			defer func() { <-sem }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

// weightedArtist is an artist with how much they matter to what we're matching.
type weightedArtist struct {
	ID, Name string
	Weight   float64
}

// similarArtist is a library artist close to one or more seeds. Score adds up
// across seeds, so someone close to several beats someone close to one.
type similarArtist struct {
	Name  string
	Seed  string // the seed they are closest to, for "Similar to …"
	Score float64
	best  float64
}

// similarArtists finds artists close to the seeds, leaving out the seeds and
// anyone in known. A failed lookup just contributes nothing.
func (h *recommender) similarArtists(ctx context.Context, ap url.Values, seeds []weightedArtist, known map[string]bool) []similarArtist {
	if len(seeds) > recSimilarSeeds {
		seeds = seeds[:recSimilarSeeds]
	}
	found := make([][]navidrome.ArtistRef, len(seeds))
	eachLimited(len(seeds), func(i int) {
		if seeds[i].ID == "" {
			return
		}
		refs, err := h.nd.GetSimilarArtists(ctx, seeds[i].ID, recSimilarPerSeed, ap)
		if err != nil {
			h.log.Warn("recommend: similar artists failed", "artist", seeds[i].Name, "err", err)
			return
		}
		found[i] = refs
	})

	byName := map[string]*similarArtist{}
	for i, refs := range found {
		for rank, ref := range refs {
			key := strings.ToLower(ref.Name)
			if key == "" || known[key] || strings.EqualFold(ref.Name, seeds[i].Name) {
				continue
			}
			score := seeds[i].Weight * (1 - float64(rank)/float64(2*recSimilarPerSeed))
			a := byName[key]
			if a == nil {
				a = &similarArtist{Name: ref.Name}
				byName[key] = a
			}
			a.Score += score
			if score > a.best {
				a.best, a.Seed = score, seeds[i].Name
			}
		}
	}
	out := make([]similarArtist, 0, len(byName))
	for _, a := range byName {
		out = append(out, *a)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Name < out[j].Name
	})
	if len(out) > recSimilarKept {
		out = out[:recSimilarKept]
	}
	return out
}

// topSongs fetches popular library songs for each artist, in the same order.
func (h *recommender) topSongs(ctx context.Context, ap url.Values, artists []string) [][]navidrome.Song {
	out := make([][]navidrome.Song, len(artists))
	eachLimited(len(artists), func(i int) {
		songs, err := h.nd.GetTopSongs(ctx, artists[i], recTopSongs, ap)
		if err != nil {
			h.log.Warn("recommend: top songs failed", "artist", artists[i], "err", err)
			return
		}
		out[i] = songs
	})
	return out
}

// stillInLibrary refreshes songs taken from play history against the library as
// the caller sees it, dropping any that have gone or that they can't access.
// Other failures (a timeout, say) keep the song as it was recorded.
func (h *recommender) stillInLibrary(ctx context.Context, ap url.Values, songs []subsonic.Child) []subsonic.Child {
	gone := make([]bool, len(songs))
	fresh := make([]*navidrome.Song, len(songs))
	eachLimited(len(songs), func(i int) {
		s, err := h.nd.GetSong(ctx, songs[i].ID, ap)
		if err != nil {
			gone[i] = navidrome.IsNotFound(err)
			return
		}
		fresh[i] = s
	})
	out := make([]subsonic.Child, 0, len(songs))
	for i, c := range songs {
		if gone[i] {
			continue
		}
		if fresh[i] != nil {
			n := toChildren([]navidrome.Song{*fresh[i]}, c.Reason)[0]
			n.From = c.From
			c = n
		}
		out = append(out, c)
	}
	return out
}

// scoredSong is one song heard by someone, with how strongly it counts.
type scoredSong struct {
	Play  store.Play
	Score float64
}

// rankSongs scores each distinct song in plays by weight(play), best first.
func rankSongs(plays []store.Play, weight func(store.Play) float64) []scoredSong {
	idx := map[string]int{}
	var out []scoredSong
	for _, p := range plays {
		i, ok := idx[p.SongID]
		if !ok {
			i = len(out)
			idx[p.SongID] = i
			out = append(out, scoredSong{Play: p})
		}
		out[i].Score += weight(p)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Score > out[j].Score })
	return out
}

// rankArtists adds the song scores up by artist, best first, as shares of 1.
func rankArtists(songs []scoredSong) []weightedArtist {
	idx := map[string]int{}
	var out []weightedArtist
	var total float64
	for _, s := range songs {
		key := strings.ToLower(s.Play.Artist)
		if key == "" {
			continue
		}
		i, ok := idx[key]
		if !ok {
			i = len(out)
			idx[key] = i
			out = append(out, weightedArtist{Name: s.Play.Artist})
		}
		if out[i].ID == "" {
			out[i].ID = s.Play.ArtistID
		}
		out[i].Weight += s.Score
		total += s.Score
	}
	for i := range out {
		out[i].Weight /= total
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Weight > out[j].Weight })
	return out
}

// recency halves a play's weight every halfLife days.
func recency(now, at time.Time, halfLife float64) float64 {
	days := now.Sub(at).Hours() / 24
	if days < 0 {
		days = 0
	}
	return math.Pow(0.5, days/halfLife)
}

func playChild(p store.Play) subsonic.Child {
	return subsonic.Child{
		ID: p.SongID, Title: p.Title, Album: p.Album, Artist: p.Artist, ArtistID: p.ArtistID,
		AlbumID: p.AlbumID, CoverArt: p.CoverArt, Duration: p.Duration, Suffix: p.Suffix,
		ContentType: p.ContentType, BitRate: p.BitRate, Type: "music",
	}
}

// picker collects songs without repeats: not the same id, not the same title by
// the same artist (another release of it), and no more than a few per artist.
type picker struct {
	ids       map[string]bool
	titles    map[string]bool
	perArtist map[string]int
	cap       int
	songs     []subsonic.Child
}

func newPicker(perArtist int) *picker {
	return &picker{ids: map[string]bool{}, titles: map[string]bool{}, perArtist: map[string]int{}, cap: perArtist}
}

func titleKey(artist, title string) string {
	return strings.ToLower(strings.TrimSpace(artist) + "\x00" + strings.TrimSpace(title))
}

// exclude marks a song as already taken without adding it.
func (p *picker) exclude(id, artist, title string) {
	p.ids[id] = true
	p.titles[titleKey(artist, title)] = true
}

func (p *picker) add(c subsonic.Child) bool {
	tk, ak := titleKey(c.Artist, c.Title), strings.ToLower(c.Artist)
	if c.ID == "" || p.ids[c.ID] || p.titles[tk] || p.perArtist[ak] >= p.cap {
		return false
	}
	p.exclude(c.ID, c.Artist, c.Title)
	p.perArtist[ak]++
	p.songs = append(p.songs, c)
	return true
}

func seeded(key string) *rand.Rand { return rand.New(rand.NewSource(int64(hashSeed(key)))) }

// randomByGenre returns random library songs for each of the three heaviest
// genres, in the same order.
func (h *recommender) randomByGenre(ctx context.Context, ap url.Values, genres []weightedArtist, count int) [][]navidrome.Song {
	if len(genres) > 3 {
		genres = genres[:3]
	}
	out := make([][]navidrome.Song, len(genres))
	eachLimited(len(genres), func(i int) {
		songs, err := h.nd.GetRandomSongsByGenre(ctx, genres[i].Name, count, ap)
		if err != nil {
			h.log.Warn("recommend: genre lookup failed", "genre", genres[i].Name, "err", err)
			return
		}
		out[i] = songs
	})
	return out
}
