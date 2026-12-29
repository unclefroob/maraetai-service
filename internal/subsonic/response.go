// Package subsonic encodes Subsonic-API-shaped responses in the format the
// client asked for (xml default, json, or jsonp), so the Maraetai apps can
// reuse their existing Subsonic response decoders against our endpoints.
package subsonic

import (
	"encoding/json"
	"encoding/xml"
	"net/http"
	"net/url"
)

// Protocol metadata advertised in every response.
const (
	Version    = "1.16.1"
	ServerType = "maraetai-service"
)

// Subsonic error codes used here.
const (
	ErrGeneric           = 0
	ErrRequiredParam     = 10
	ErrWrongCredentials  = 40
	ErrUserNotAuthorized = 50
	ErrNotFound          = 70
)

// Child mirrors the Subsonic "Child" object for a song, plus a non-standard
// playedAt (unix seconds) extension carrying the time of the recorded play.
type Child struct {
	ID       string `xml:"id,attr" json:"id"`
	IsDir    bool   `xml:"isDir,attr" json:"isDir"`
	Title    string `xml:"title,attr" json:"title"`
	Album    string `xml:"album,attr,omitempty" json:"album,omitempty"`
	Artist   string `xml:"artist,attr,omitempty" json:"artist,omitempty"`
	ArtistID string `xml:"artistId,attr,omitempty" json:"artistId,omitempty"`
	Genre    string `xml:"genre,attr,omitempty" json:"genre,omitempty"`
	AlbumID  string `xml:"albumId,attr,omitempty" json:"albumId,omitempty"`
	CoverArt string `xml:"coverArt,attr,omitempty" json:"coverArt,omitempty"`
	Duration int    `xml:"duration,attr,omitempty" json:"duration,omitempty"`
	Suffix   string `xml:"suffix,attr,omitempty" json:"suffix,omitempty"`
	BitRate  int    `xml:"bitRate,attr,omitempty" json:"bitRate,omitempty"`
	Type     string `xml:"type,attr,omitempty" json:"type,omitempty"`
	// ContentType carries the MIME type so clients can classify lossless vs lossy.
	ContentType string `xml:"contentType,attr,omitempty" json:"contentType,omitempty"`
	PlayedAt    int64  `xml:"playedAt,attr,omitempty" json:"playedAt,omitempty"`
	// PlayCount is a non-standard extension carrying the play count for
	// aggregate responses (e.g. getOnRepeat).
	PlayCount int `xml:"playCount,attr,omitempty" json:"playCount,omitempty"`
	// Reason is a non-standard extension explaining why a song was recommended
	// (e.g. getSongsForYou: "Because you play AGA").
	Reason string `xml:"reason,attr,omitempty" json:"reason,omitempty"`
	// From is a non-standard extension used by getMix: whose listening the song
	// came from, relative to the caller ("me", "them" or "both").
	From string `xml:"from,attr,omitempty" json:"from,omitempty"`
}

// PlaylistSuggestions is the getPlaylistSuggestions response: a ranked pool the
// client shows a few of and draws replacements from. Basis is "playlist", or
// "recent" when the playlist was empty and the songs come from recent listening.
type PlaylistSuggestions struct {
	Basis string  `xml:"basis,attr" json:"basis"`
	Song  []Child `xml:"song" json:"song,omitempty"`
}

// Daylist is the getDaylist response. Songs without a reason are ones the user
// has been playing; songs with one are new to them. No songs means there isn't
// enough recent listening to build one.
type Daylist struct {
	ID         string  `xml:"id,attr" json:"id"`
	Name       string  `xml:"name,attr" json:"name"`
	Part       string  `xml:"part,attr" json:"part"`
	ValidUntil int64   `xml:"validUntil,attr" json:"validUntil"`
	Song       []Child `xml:"song" json:"song,omitempty"`
}

// Mix is a playlist shared by two people. Status is relative to the caller:
// "waiting" (they were invited), "invited" (the caller was) or "active".
type Mix struct {
	ID      int64   `xml:"id,attr" json:"id"`
	Partner string  `xml:"partner,attr" json:"partner"`
	Status  string  `xml:"status,attr" json:"status"`
	Song    []Child `xml:"song" json:"song,omitempty"`
}

// Mixes is the getMixes response.
type Mixes struct {
	Mix []Mix `xml:"mix" json:"mix,omitempty"`
}

// MixPerson is someone the caller can invite to a mix.
type MixPerson struct {
	Name string `xml:"name,attr" json:"name"`
}

// MixPeople is the getMixPeople response.
type MixPeople struct {
	Person []MixPerson `xml:"person" json:"person,omitempty"`
}

// RecentlyPlayed is the container for the getRecentlyPlayed response.
type RecentlyPlayed struct {
	Song []Child `xml:"song" json:"song,omitempty"`
}

// ArtistSongs is the container for the getArtistSongs response (every song in
// an artist's discography, in album order).
type ArtistSongs struct {
	Song []Child `xml:"song" json:"song,omitempty"`
}

// OnRepeat is the container for the getOnRepeat response (most-replayed songs).
type OnRepeat struct {
	Song []Child `xml:"song" json:"song,omitempty"`
}

// SongsForYou is the container for the getSongsForYou response (a personalized mix).
type SongsForYou struct {
	Song []Child `xml:"song" json:"song,omitempty"`
}

// Favourites is the container for the getFavourites response (a page of the
// user's starred songs).
type Favourites struct {
	Song []Child `xml:"song" json:"song,omitempty"`
}

// Artist is a library artist in the getArtistList response.
type Artist struct {
	ID         string `xml:"id,attr" json:"id"`
	Name       string `xml:"name,attr" json:"name"`
	CoverArt   string `xml:"coverArt,attr,omitempty" json:"coverArt,omitempty"`
	AlbumCount int    `xml:"albumCount,attr,omitempty" json:"albumCount,omitempty"`
}

// ArtistsPage is the container for the getArtistList response (one page of the
// flattened artist index).
type ArtistsPage struct {
	Artist []Artist `xml:"artist" json:"artist,omitempty"`
}

// User is a minimal Subsonic user record for the getUsers response — just the
// username, since the proxy only ever learns other users' names (not their
// roles/quotas) from local play history.
type User struct {
	Username string `xml:"username,attr" json:"username"`
}

// Users is the container for the getUsers response.
type Users struct {
	User []User `xml:"user" json:"user,omitempty"`
}

type apiError struct {
	Code    int    `xml:"code,attr" json:"code"`
	Message string `xml:"message,attr" json:"message"`
}

// body holds the optional members of a response. Exactly one feature member is
// set per response (plus error on failure).
type body struct {
	Status         string          `xml:"status,attr" json:"status"`
	Version        string          `xml:"version,attr" json:"version"`
	Type           string          `xml:"type,attr" json:"type"`
	ServerVersion  string          `xml:"serverVersion,attr,omitempty" json:"serverVersion,omitempty"`
	Error          *apiError       `xml:"error,omitempty" json:"error,omitempty"`
	RecentlyPlayed *RecentlyPlayed `xml:"recentlyPlayed,omitempty" json:"recentlyPlayed,omitempty"`
	ArtistSongs    *ArtistSongs    `xml:"artistSongs,omitempty" json:"artistSongs,omitempty"`
	OnRepeat       *OnRepeat       `xml:"onRepeat,omitempty" json:"onRepeat,omitempty"`
	SongsForYou    *SongsForYou    `xml:"songsForYou,omitempty" json:"songsForYou,omitempty"`
	Favourites     *Favourites     `xml:"favourites,omitempty" json:"favourites,omitempty"`
	ArtistsPage    *ArtistsPage    `xml:"artistList,omitempty" json:"artistList,omitempty"`
	Users          *Users          `xml:"users,omitempty" json:"users,omitempty"`

	PlaylistSuggestions *PlaylistSuggestions `xml:"playlistSuggestions,omitempty" json:"playlistSuggestions,omitempty"`
	Daylist             *Daylist             `xml:"daylist,omitempty" json:"daylist,omitempty"`
	Mixes               *Mixes               `xml:"mixes,omitempty" json:"mixes,omitempty"`
	Mix                 *Mix                 `xml:"mix,omitempty" json:"mix,omitempty"`
	MixPeople           *MixPeople           `xml:"mixPeople,omitempty" json:"mixPeople,omitempty"`
}

type xmlEnvelope struct {
	XMLName xml.Name `xml:"subsonic-response"`
	Xmlns   string   `xml:"xmlns,attr"`
	body
}

type jsonEnvelope struct {
	Response body `json:"subsonic-response"`
}

// WriteRecentlyPlayed writes a successful getRecentlyPlayed response.
func WriteRecentlyPlayed(w http.ResponseWriter, q url.Values, songs []Child) {
	write(w, q, body{RecentlyPlayed: &RecentlyPlayed{Song: songs}})
}

// WriteArtistSongs writes a successful getArtistSongs response.
func WriteArtistSongs(w http.ResponseWriter, q url.Values, songs []Child) {
	write(w, q, body{ArtistSongs: &ArtistSongs{Song: songs}})
}

// WriteOnRepeat writes a successful getOnRepeat response.
func WriteOnRepeat(w http.ResponseWriter, q url.Values, songs []Child) {
	write(w, q, body{OnRepeat: &OnRepeat{Song: songs}})
}

// WriteSongsForYou writes a successful getSongsForYou response.
func WriteSongsForYou(w http.ResponseWriter, q url.Values, songs []Child) {
	write(w, q, body{SongsForYou: &SongsForYou{Song: songs}})
}

// WriteFavourites writes a successful getFavourites response (one page).
func WriteFavourites(w http.ResponseWriter, q url.Values, songs []Child) {
	write(w, q, body{Favourites: &Favourites{Song: songs}})
}

// WriteArtistList writes a successful getArtistList response (one page).
func WriteArtistList(w http.ResponseWriter, q url.Values, artists []Artist) {
	write(w, q, body{ArtistsPage: &ArtistsPage{Artist: artists}})
}

// WriteUsers writes a successful getUsers response.
func WriteUsers(w http.ResponseWriter, q url.Values, usernames []string) {
	users := make([]User, len(usernames))
	for i, u := range usernames {
		users[i] = User{Username: u}
	}
	write(w, q, body{Users: &Users{User: users}})
}

// WritePlaylistSuggestions writes a successful getPlaylistSuggestions response.
func WritePlaylistSuggestions(w http.ResponseWriter, q url.Values, p PlaylistSuggestions) {
	write(w, q, body{PlaylistSuggestions: &p})
}

// WriteDaylist writes a successful getDaylist response.
func WriteDaylist(w http.ResponseWriter, q url.Values, d Daylist) {
	write(w, q, body{Daylist: &d})
}

// WriteMixes writes a successful getMixes response.
func WriteMixes(w http.ResponseWriter, q url.Values, mixes []Mix) {
	write(w, q, body{Mixes: &Mixes{Mix: mixes}})
}

// WriteMix writes one mix, with its songs when they were asked for.
func WriteMix(w http.ResponseWriter, q url.Values, m Mix) {
	write(w, q, body{Mix: &m})
}

// WriteMixPeople writes a successful getMixPeople response.
func WriteMixPeople(w http.ResponseWriter, q url.Values, people []MixPerson) {
	write(w, q, body{MixPeople: &MixPeople{Person: people}})
}

// WriteOK writes an empty successful response.
func WriteOK(w http.ResponseWriter, q url.Values) {
	write(w, q, body{})
}

// WriteError writes a Subsonic error response. Note: Subsonic conveys errors in
// the body with an HTTP 200, so clients parse them uniformly.
func WriteError(w http.ResponseWriter, q url.Values, code int, msg string) {
	write(w, q, body{Error: &apiError{Code: code, Message: msg}})
}

func write(w http.ResponseWriter, q url.Values, b body) {
	b.Version = Version
	b.Type = ServerType
	if b.Error != nil {
		b.Status = "failed"
	} else {
		b.Status = "ok"
	}

	switch q.Get("f") {
	case "json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(jsonEnvelope{Response: b})
	case "jsonp":
		cb := q.Get("callback")
		if cb == "" {
			cb = "callback"
		}
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		payload, _ := json.Marshal(jsonEnvelope{Response: b})
		_, _ = w.Write([]byte(cb + "("))
		_, _ = w.Write(payload)
		_, _ = w.Write([]byte(");"))
	default: // xml
		w.Header().Set("Content-Type", "application/xml; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(xml.Header))
		enc := xml.NewEncoder(w)
		_ = enc.Encode(xmlEnvelope{Xmlns: "http://subsonic.org/restapi", body: b})
	}
}
