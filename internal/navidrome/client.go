// Package navidrome is a minimal client for the upstream Subsonic API, used to
// resolve content the proxy's own endpoints need (song metadata, an artist's
// albums/songs, top songs, similar artists, random/starred songs).
package navidrome

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Client talks to a Navidrome/Subsonic server.
type Client struct {
	base *url.URL
	http *http.Client
}

// New returns a client for the given upstream base URL.
func New(base *url.URL) *Client {
	return &Client{
		base: base,
		http: &http.Client{Timeout: 10 * time.Second},
	}
}

// Song is the subset of Subsonic song metadata we use.
type Song struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Artist      string `json:"artist"`
	ArtistID    string `json:"artistId"`
	Album       string `json:"album"`
	AlbumID     string `json:"albumId"`
	CoverArt    string `json:"coverArt"`
	Duration    int    `json:"duration"`
	Suffix      string `json:"suffix"`
	ContentType string `json:"contentType"`
	BitRate     int    `json:"bitRate"`
	Genre       string `json:"genre"`
}

// Album is an album stub. Year lets the caller order a discography.
type Album struct {
	ID   string `json:"id"`
	Year int    `json:"year"`
}

// ArtistRef is an artist reference (id + name), e.g. a similar artist.
type ArtistRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Artist is a library artist (from the getArtists index).
type Artist struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	CoverArt   string `json:"coverArt"`
	AlbumCount int    `json:"albumCount"`
}

type artistsResponse struct {
	Response struct {
		Status  string `json:"status"`
		Artists *struct {
			Index []struct {
				Artist []Artist `json:"artist"`
			} `json:"index"`
		} `json:"artists"`
		Error *apiError `json:"error"`
	} `json:"subsonic-response"`
}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type songResponse struct {
	Response struct {
		Status string    `json:"status"`
		Song   *Song     `json:"song"`
		Error  *apiError `json:"error"`
	} `json:"subsonic-response"`
}

type artistResponse struct {
	Response struct {
		Status string `json:"status"`
		Artist *struct {
			Album []Album `json:"album"`
		} `json:"artist"`
		Error *apiError `json:"error"`
	} `json:"subsonic-response"`
}

type albumResponse struct {
	Response struct {
		Status string `json:"status"`
		Album  *struct {
			ArtistID string `json:"artistId"`
			Song     []Song `json:"song"`
		} `json:"album"`
		Error *apiError `json:"error"`
	} `json:"subsonic-response"`
}

type songListResponse struct {
	Response struct {
		Status     string    `json:"status"`
		TopSongs   *songList `json:"topSongs"`
		RandomSong *songList `json:"randomSongs"`
		Starred2   *songList `json:"starred2"`
		Error      *apiError `json:"error"`
	} `json:"subsonic-response"`
}

type songList struct {
	Song []Song `json:"song"`
}

type artistInfoResponse struct {
	Response struct {
		Status      string `json:"status"`
		ArtistInfo2 *struct {
			SimilarArtist []ArtistRef `json:"similarArtist"`
		} `json:"artistInfo2"`
		Error *apiError `json:"error"`
	} `json:"subsonic-response"`
}

// GetSong fetches metadata for a song id.
func (c *Client) GetSong(ctx context.Context, id string, auth url.Values) (*Song, error) {
	var sr songResponse
	if err := c.get(ctx, "getSong.view", url.Values{"id": {id}}, auth, &sr); err != nil {
		return nil, err
	}
	if sr.Response.Status != "ok" || sr.Response.Song == nil {
		return nil, subsonicError(sr.Response.Error, "getSong")
	}
	return sr.Response.Song, nil
}

// GetArtist returns an artist's album stubs, in the server's order.
func (c *Client) GetArtist(ctx context.Context, id string, auth url.Values) ([]Album, error) {
	var ar artistResponse
	if err := c.get(ctx, "getArtist.view", url.Values{"id": {id}}, auth, &ar); err != nil {
		return nil, err
	}
	if ar.Response.Status != "ok" || ar.Response.Artist == nil {
		return nil, subsonicError(ar.Response.Error, "getArtist")
	}
	return ar.Response.Artist.Album, nil
}

// GetAlbum returns the songs of an album, in track order.
func (c *Client) GetAlbum(ctx context.Context, id string, auth url.Values) ([]Song, error) {
	var ar albumResponse
	if err := c.get(ctx, "getAlbum.view", url.Values{"id": {id}}, auth, &ar); err != nil {
		return nil, err
	}
	if ar.Response.Status != "ok" || ar.Response.Album == nil {
		return nil, subsonicError(ar.Response.Error, "getAlbum")
	}
	return ar.Response.Album.Song, nil
}

// GetAlbumArtistID returns the artist id that owns an album — used to resolve an
// artist id from a play (which only carries the album id).
func (c *Client) GetAlbumArtistID(ctx context.Context, albumID string, auth url.Values) (string, error) {
	var ar albumResponse
	if err := c.get(ctx, "getAlbum.view", url.Values{"id": {albumID}}, auth, &ar); err != nil {
		return "", err
	}
	if ar.Response.Status != "ok" || ar.Response.Album == nil {
		return "", subsonicError(ar.Response.Error, "getAlbum")
	}
	return ar.Response.Album.ArtistID, nil
}

// GetTopSongs returns an artist's most popular songs (by name).
func (c *Client) GetTopSongs(ctx context.Context, artistName string, count int, auth url.Values) ([]Song, error) {
	var sr songListResponse
	extra := url.Values{"artist": {artistName}, "count": {strconv.Itoa(count)}}
	if err := c.get(ctx, "getTopSongs.view", extra, auth, &sr); err != nil {
		return nil, err
	}
	if sr.Response.Status != "ok" {
		return nil, subsonicError(sr.Response.Error, "getTopSongs")
	}
	if sr.Response.TopSongs == nil {
		return nil, nil
	}
	return sr.Response.TopSongs.Song, nil
}

type playlistResponse struct {
	Response struct {
		Status   string `json:"status"`
		Playlist *struct {
			Entry []Song `json:"entry"`
		} `json:"playlist"`
		Error *apiError `json:"error"`
	} `json:"subsonic-response"`
}

// GetPlaylistSongs returns a playlist's songs. Upstream applies the caller's own
// access, so a private playlist of someone else's comes back as an error.
func (c *Client) GetPlaylistSongs(ctx context.Context, id string, auth url.Values) ([]Song, error) {
	var pr playlistResponse
	if err := c.get(ctx, "getPlaylist.view", url.Values{"id": {id}}, auth, &pr); err != nil {
		return nil, err
	}
	if pr.Response.Status != "ok" || pr.Response.Playlist == nil {
		return nil, subsonicError(pr.Response.Error, "getPlaylist")
	}
	return pr.Response.Playlist.Entry, nil
}

// GetRandomSongsByGenre returns random library songs tagged with a genre.
func (c *Client) GetRandomSongsByGenre(ctx context.Context, genre string, count int, auth url.Values) ([]Song, error) {
	return c.randomSongs(ctx, url.Values{"size": {strconv.Itoa(count)}, "genre": {genre}}, auth)
}

// GetRandomSongs returns random songs from the library.
func (c *Client) GetRandomSongs(ctx context.Context, count int, auth url.Values) ([]Song, error) {
	return c.randomSongs(ctx, url.Values{"size": {strconv.Itoa(count)}}, auth)
}

func (c *Client) randomSongs(ctx context.Context, extra, auth url.Values) ([]Song, error) {
	var sr songListResponse
	if err := c.get(ctx, "getRandomSongs.view", extra, auth, &sr); err != nil {
		return nil, err
	}
	if sr.Response.Status != "ok" {
		return nil, subsonicError(sr.Response.Error, "getRandomSongs")
	}
	if sr.Response.RandomSong == nil {
		return nil, nil
	}
	return sr.Response.RandomSong.Song, nil
}

// GetStarredSongs returns the user's starred (favourite) songs.
func (c *Client) GetStarredSongs(ctx context.Context, auth url.Values) ([]Song, error) {
	var sr songListResponse
	if err := c.get(ctx, "getStarred2.view", nil, auth, &sr); err != nil {
		return nil, err
	}
	if sr.Response.Status != "ok" {
		return nil, subsonicError(sr.Response.Error, "getStarred2")
	}
	if sr.Response.Starred2 == nil {
		return nil, nil
	}
	return sr.Response.Starred2.Song, nil
}

// GetSimilarArtists returns artists similar to the given artist id (getArtistInfo2).
// Tolerant: this can call out to last.fm via Navidrome, so callers treat a
// failure/empty as "no discovery" rather than fatal.
// GetArtists returns the full library artist index, flattened across index
// groups (the proxy pages it for getArtistList).
func (c *Client) GetArtists(ctx context.Context, auth url.Values) ([]Artist, error) {
	var ar artistsResponse
	if err := c.get(ctx, "getArtists.view", nil, auth, &ar); err != nil {
		return nil, err
	}
	if ar.Response.Status != "ok" || ar.Response.Artists == nil {
		return nil, subsonicError(ar.Response.Error, "getArtists")
	}
	var out []Artist
	for _, idx := range ar.Response.Artists.Index {
		out = append(out, idx.Artist...)
	}
	return out, nil
}

func (c *Client) GetSimilarArtists(ctx context.Context, artistID string, count int, auth url.Values) ([]ArtistRef, error) {
	var ar artistInfoResponse
	extra := url.Values{"id": {artistID}, "count": {strconv.Itoa(count)}}
	if err := c.get(ctx, "getArtistInfo2.view", extra, auth, &ar); err != nil {
		return nil, err
	}
	if ar.Response.Status != "ok" || ar.Response.ArtistInfo2 == nil {
		return nil, subsonicError(ar.Response.Error, "getArtistInfo2")
	}
	return ar.Response.ArtistInfo2.SimilarArtist, nil
}

// User is the subset of Subsonic user info we need (admin check).
type User struct {
	Username  string `json:"username"`
	AdminRole bool   `json:"adminRole"`
}

type userResponse struct {
	Response struct {
		Status string    `json:"status"`
		User   *User     `json:"user"`
		Error  *apiError `json:"error"`
	} `json:"subsonic-response"`
}

// GetUser returns Subsonic user info for the given username. A user may
// always look up themselves; looking up someone else requires the caller to
// be a Navidrome admin, which Navidrome enforces upstream (returns an error
// otherwise) — this is the same call the web app itself uses to decide
// whether to show its Admin nav item.
func (c *Client) GetUser(ctx context.Context, username string, auth url.Values) (*User, error) {
	var ur userResponse
	if err := c.get(ctx, "getUser.view", url.Values{"username": {username}}, auth, &ur); err != nil {
		return nil, err
	}
	if ur.Response.Status != "ok" || ur.Response.User == nil {
		return nil, subsonicError(ur.Response.Error, "getUser")
	}
	return ur.Response.User, nil
}

// get issues an authenticated Subsonic GET and decodes the JSON body into out.
// `extra` carries endpoint-specific params; the caller passes the originating
// request's auth params (u, t, s / p, c, v), so this reuses the same credentials.
func (c *Client) get(ctx context.Context, endpoint string, extra, auth url.Values, out any) error {
	u := *c.base
	u.Path = singleJoiningSlash(c.base.Path, "/rest/"+endpoint)

	q := url.Values{}
	for _, k := range []string{"u", "t", "s", "p", "c", "v"} {
		if v := auth.Get(k); v != "" {
			q.Set(k, v)
		}
	}
	for k, vs := range extra {
		for _, v := range vs {
			q.Set(k, v)
		}
	}
	if q.Get("c") == "" {
		q.Set("c", "maraetai-service")
	}
	if q.Get("v") == "" {
		q.Set("v", "1.16.1")
	}
	q.Set("f", "json")
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("%s request: %w", endpoint, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: upstream status %d", endpoint, resp.StatusCode)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("%s decode: %w", endpoint, err)
	}
	return nil
}

// APIError is a failure the upstream reported in the response body.
type APIError struct {
	Endpoint string
	Code     int
	Message  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s: subsonic error %d: %s", e.Endpoint, e.Code, e.Message)
}

// IsNotFound reports whether upstream said the item doesn't exist (or that this
// user can't see it), as opposed to a timeout or an outage.
func IsNotFound(err error) bool {
	var e *APIError
	return errors.As(err, &e) && e.Code == 70
}

func subsonicError(e *apiError, endpoint string) error {
	if e != nil {
		return &APIError{Endpoint: endpoint, Code: e.Code, Message: e.Message}
	}
	return fmt.Errorf("%s: empty or failed response", endpoint)
}

func singleJoiningSlash(a, b string) string {
	switch {
	case a == "" || a == "/":
		return b
	case a[len(a)-1] == '/' && b[0] == '/':
		return a + b[1:]
	case a[len(a)-1] != '/' && b[0] != '/':
		return a + "/" + b
	}
	return a + b
}
