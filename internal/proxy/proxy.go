// Package proxy implements the transparent Navidrome reverse proxy.
//
// Everything is forwarded upstream unchanged by default. Specific routes are
// registered ahead of the catch-all so future milestones can tee or augment
// individual Subsonic endpoints (e.g. /rest/scrobble, /rest/getRecentlyPlayed)
// without touching the audio/streaming hot path.
package proxy

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"

	"github.com/unclefroob/maraetai-service/internal/auth"
	"github.com/unclefroob/maraetai-service/internal/navidrome"
	"github.com/unclefroob/maraetai-service/internal/store"
	"github.com/unclefroob/maraetai-service/internal/web"
)

// New builds the top-level handler: a router whose catch-all is a streaming
// reverse proxy to the given Navidrome upstream.
//
// If st is non-nil, scrobble requests are tee'd into the play store before
// being forwarded. A nil store yields a pure passthrough proxy.
//
// navidromePublicURL is an optional browser-reachable Navidrome URL surfaced to
// the web app (admin "manage users" link-out); empty disables the link.
//
// videosDir is where curated background-video clips live (named
// <songId>.mp4 / <albumId>.mp4), served by getTrackVideo. An empty string is
// fine — the handler simply never finds a file and every request 404s.
func New(upstream *url.URL, st *store.Store, navidromePublicURL string, videosDir string, log *slog.Logger) http.Handler {
	rp := httputil.NewSingleHostReverseProxy(upstream)

	// FlushInterval -1 flushes writes to the client immediately, so audio
	// streams (stream/download) and chunked responses are never buffered.
	rp.FlushInterval = -1

	// Preserve the default director's path/query rewriting, but also point the
	// Host header at the upstream so Navidrome sees a coherent request.
	inner := rp.Director
	rp.Director = func(r *http.Request) {
		inner(r)
		r.Host = upstream.Host
	}

	rp.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		log.Error("upstream proxy error", "path", r.URL.Path, "err", err)
		http.Error(w, "upstream unavailable", http.StatusBadGateway)
	}

	mux := http.NewServeMux()
	nd := navidrome.New(upstream)

	// Liveness check for the proxy itself (does not touch Navidrome).
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	// M1: tee scrobbles into the play store, then forward unchanged. Subsonic
	// clients may call the endpoint with or without the ".view" suffix.
	if st != nil {
		tee := &scrobbleTee{
			next:  rp,
			store: st,
			meta:  newMetaResolver(navidrome.New(upstream)),
			log:   log,
		}
		mux.Handle("/rest/scrobble", tee)
		mux.Handle("/rest/scrobble.view", tee)

		// M2: serve per-song de-duplicated recent plays from the store. Auth is
		// validated against upstream (forward-and-validate); no local user table.
		recents := &recentsHandler{
			store: st,
			auth:  auth.NewValidator(upstream),
			nd:    nd,
			log:   log,
		}
		mux.Handle("/rest/getRecentlyPlayed", recents)
		mux.Handle("/rest/getRecentlyPlayed.view", recents)

		// On Repeat: the user's most-replayed songs (song-level, from the store).
		onRepeat := &onRepeatHandler{
			store: st,
			auth:  auth.NewValidator(upstream),
			log:   log,
		}
		mux.Handle("/rest/getOnRepeat", onRepeat)
		mux.Handle("/rest/getOnRepeat.view", onRepeat)

		// Personalized "Songs for you" mix, built from play history.
		songsForYou := newSongsForYouHandler(st, auth.NewValidator(upstream), navidrome.New(upstream), log)
		mux.Handle("/rest/getSongsForYou", songsForYou)
		mux.Handle("/rest/getSongsForYou.view", songsForYou)

		// getUsers: Navidrome's own implementation only ever returns the
		// caller, so for an admin this merges in every username known to the
		// local play store (see usersHandler) — otherwise the admin web UI's
		// per-user stats picker has no one else to offer.
		users := &usersHandler{
			store: st,
			auth:  auth.NewValidator(upstream),
			nd:    nd,
			log:   log,
		}
		mux.Handle("/rest/getUsers", users)
		mux.Handle("/rest/getUsers.view", users)

		// Playlist suggestions, the daylist and two-person mixes.
		registerRecommendations(mux, newRecommender(st, nd, log), auth.NewValidator(upstream))

		// M4: JSON stats API + the embedded SPA that consumes it (and the
		// recents endpoint above). The SPA lives at /app/ so it never shadows
		// the Subsonic surface forwarded to Navidrome.
		mux.Handle("/api/stats", &statsHandler{
			store: st,
			auth:  auth.NewValidator(upstream),
			nd:    nd,
			log:   log,
		})
		mux.Handle("/app/", http.StripPrefix("/app/", web.Handler()))
		mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/app/", http.StatusMovedPermanently)
		})

		// Non-secret client config for the web app (e.g. the Navidrome admin
		// URL for the "manage users" link-out). No auth: it exposes only a URL.
		mux.HandleFunc("/api/config", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_ = json.NewEncoder(w).Encode(map[string]string{"navidromeUrl": navidromePublicURL})
		})
	}

	// getArtistSongs: whole-discography fan-out done server-side, so the client
	// pays one round-trip. Doesn't need the play store, so it's always offered.
	artistSongs := &artistSongsHandler{nd: navidrome.New(upstream), log: log}
	mux.Handle("/rest/getArtistSongs", artistSongs)
	mux.Handle("/rest/getArtistSongs.view", artistSongs)

	// getFavourites: paged, slim view of starred songs (the proxy pages the
	// non-pageable getStarred2 on the fast side). Auth-only, no play store.
	favourites := newFavouritesHandler(auth.NewValidator(upstream), navidrome.New(upstream), log)
	mux.Handle("/rest/getFavourites", favourites)
	mux.Handle("/rest/getFavourites.view", favourites)

	// getArtistList: paged, slim view of the artist index (the proxy pages the
	// non-pageable getArtists on the fast side). Auth-only, no play store.
	artists := newArtistsHandler(auth.NewValidator(upstream), navidrome.New(upstream), log)
	mux.Handle("/rest/getArtistList", artists)
	mux.Handle("/rest/getArtistList.view", artists)

	// getTrackVideo: a self-curated background video clip for the current
	// track (or its album), if one exists in videosDir. Auth-only, no play
	// store — existence is a filesystem check, not a DB row.
	trackVideo := newTrackVideoHandler(auth.NewValidator(upstream), navidrome.New(upstream), videosDir, log)
	mux.Handle("/rest/getTrackVideo", trackVideo)
	mux.Handle("/rest/getTrackVideo.view", trackVideo)

	// search3/search2: forwarded upstream, but with lyrics-blob "artists"
	// stripped from the result. Mistagged files can put a whole LRC sheet in
	// ID3's TEXT (lyricist) frame, which Navidrome turns into an artist row
	// that then matches any query hitting a word in the lyrics. Fail-open: an
	// unparseable response is passed through untouched.
	search := newSearchFilter(upstream, log)
	for _, p := range []string{"/rest/search3", "/rest/search3.view", "/rest/search2", "/rest/search2.view"} {
		mux.Handle(p, search)
	}

	// Catch-all: forward everything else to Navidrome untouched.
	mux.Handle("/", rp)

	return logging(log, mux)
}

// logging wraps a handler with structured access logging. The wrapper
// preserves http.Flusher so streaming responses still flush incrementally.
func logging(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rw, r)
		log.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"bytes", rw.bytes,
		)
	})
}

// statusWriter captures the response status and byte count while transparently
// forwarding Flush so streamed bodies are not buffered.
type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int
	wrote  bool
}

func (w *statusWriter) WriteHeader(code int) {
	if !w.wrote {
		w.status = code
		w.wrote = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	w.wrote = true
	n, err := w.ResponseWriter.Write(b)
	w.bytes += n
	return n, err
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
