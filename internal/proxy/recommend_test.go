package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unclefroob/maraetai-service/internal/auth"
	"github.com/unclefroob/maraetai-service/internal/navidrome"
	"github.com/unclefroob/maraetai-service/internal/store"
)

// fakeLibrary is a small Navidrome: any "<artist>-<n>" song exists unless it is
// listed as gone, and every artist has five popular songs.
type fakeLibrary struct {
	playlists map[string][]string // id → song ids
	genre     map[string]string   // artist → genre
	similar   map[string][]string // artist → similar artists
	gone      map[string]bool
	noTop     bool // no outside data on popular songs
}

func (f *fakeLibrary) song(id string) map[string]any {
	artist, n, _ := strings.Cut(id, "-")
	return map[string]any{"id": id, "title": "Song " + n, "artist": artist, "artistId": "id-" + artist, "genre": f.genre[artist], "duration": 200}
}

func (f *fakeLibrary) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	resp := map[string]any{"status": "ok"}
	missing := func() {
		resp["status"] = "failed"
		resp["error"] = map[string]any{"code": 70, "message": "not found"}
	}
	songs := func(ids []string) []any {
		out := []any{}
		for _, id := range ids {
			out = append(out, f.song(id))
		}
		return out
	}
	five := func(artist string) (ids []string) {
		for i := 1; i <= 5; i++ {
			ids = append(ids, fmt.Sprintf("%s-%d", artist, i))
		}
		return ids
	}
	switch strings.TrimPrefix(r.URL.Path, "/rest/") {
	case "ping.view":
		if q.Get("t") == "bad" {
			resp["status"] = "failed"
		}
	case "getSong.view":
		if f.gone[q.Get("id")] {
			missing()
		} else {
			resp["song"] = f.song(q.Get("id"))
		}
	case "getPlaylist.view":
		if ids, ok := f.playlists[q.Get("id")]; ok {
			resp["playlist"] = map[string]any{"entry": songs(ids)}
		} else {
			missing()
		}
	case "getArtistInfo2.view":
		refs := []any{}
		for _, a := range f.similar[strings.TrimPrefix(q.Get("id"), "id-")] {
			refs = append(refs, map[string]any{"id": "id-" + a, "name": a})
		}
		resp["artistInfo2"] = map[string]any{"similarArtist": refs}
	case "getTopSongs.view":
		if !f.noTop {
			resp["topSongs"] = map[string]any{"song": songs(five(q.Get("artist")))}
		}
	case "getRandomSongs.view":
		var ids []string
		for artist, g := range f.genre {
			if g != "" && g == q.Get("genre") {
				ids = append(ids, five(artist)...)
			}
		}
		resp["randomSongs"] = map[string]any{"song": songs(ids)}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"subsonic-response": resp})
}

type recSong struct{ ID, Artist, Reason, From string }

type recReply struct {
	Status string
	Error  *struct{ Code int }

	PlaylistSuggestions struct {
		Basis string
		Song  []recSong
	}
	Daylist struct {
		ID, Name, Part string
		ValidUntil     int64
		Song           []recSong
	}
	Mix struct {
		ID              int64
		Partner, Status string
		Song            []recSong
	}
	Mixes struct {
		Mix []struct {
			ID              int64
			Partner, Status string
		}
	}
	MixPeople struct{ Person []struct{ Name string } }
}

type recEnv struct {
	t   *testing.T
	st  *store.Store
	mux *http.ServeMux
	now time.Time
}

func newRecEnv(t *testing.T, lib *fakeLibrary, now time.Time) *recEnv {
	t.Helper()
	up := httptest.NewServer(lib)
	t.Cleanup(up.Close)
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	u, _ := url.Parse(up.URL)
	e := &recEnv{t: t, st: st, mux: http.NewServeMux(), now: now}
	rec := newRecommender(st, navidrome.New(u), slog.New(slog.NewTextHandler(io.Discard, nil)))
	rec.now = func() time.Time { return e.now }
	registerRecommendations(e.mux, rec, auth.NewValidator(u))
	return e
}

func (e *recEnv) play(user, song string, at time.Time) {
	e.t.Helper()
	artist, n, _ := strings.Cut(song, "-")
	if err := e.st.InsertPlay(context.Background(), store.Play{User: user, SongID: song, PlayedAt: at,
		Title: "Song " + n, Artist: artist, ArtistID: "id-" + artist}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *recEnv) call(user, path string) recReply {
	e.t.Helper()
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, httptest.NewRequest("GET", "/rest/"+path+sep+"u="+user+"&t=good&s=x&f=json", nil))
	var body struct {
		R recReply `json:"subsonic-response"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		e.t.Fatalf("%s: %v: %s", path, err, w.Body.String())
	}
	return body.R
}

func (e *recEnv) people(user string) string {
	var names []string
	for _, p := range e.call(user, "getMixPeople").MixPeople.Person {
		names = append(names, p.Name)
	}
	return strings.Join(names, ",")
}

func (e *recEnv) mixes(user string) string {
	var out []string
	for _, m := range e.call(user, "getMixes").Mixes.Mix {
		out = append(out, m.Partner+":"+m.Status)
	}
	return strings.Join(out, ",")
}

func artistsOf(songs []recSong) map[string]int {
	out := map[string]int{}
	for _, s := range songs {
		out[s.Artist]++
	}
	return out
}

var tuesday7pm = time.Date(2026, 12, 29, 19, 0, 0, 0, time.UTC)

func TestPlaylistSuggestionsRankAndExclude(t *testing.T) {
	lib := &fakeLibrary{
		playlists: map[string][]string{"p": {"A-1", "A-2", "B-1", "C-1"}},
		// Near is close to all three; Far only to the least represented one.
		similar: map[string][]string{"A": {"Near", "B"}, "B": {"Near"}, "C": {"Far", "Near"}},
	}
	e := newRecEnv(t, lib, tuesday7pm)
	r := e.call("ann", "getPlaylistSuggestions?id=p").PlaylistSuggestions
	if r.Basis != "playlist" || len(r.Song) == 0 {
		t.Fatalf("got %+v", r)
	}
	if r.Song[0].Artist != "Near" {
		t.Errorf("first = %+v, want the artist close to the whole playlist", r.Song[0])
	}
	first := map[string]int{}
	for i, s := range r.Song {
		if _, ok := first[s.Artist]; !ok {
			first[s.Artist] = i
		}
		if s.ID == "A-1" || s.ID == "A-2" || s.ID == "B-1" || s.ID == "C-1" {
			t.Errorf("%s is already in the playlist", s.ID)
		}
		if s.Reason == "" {
			t.Errorf("%s has no reason", s.ID)
		}
	}
	if far, ok := first["Far"]; !ok || far <= first["Near"] {
		t.Errorf("Far at %d (found %v), want it after Near", far, ok)
	}
	for a, n := range artistsOf(r.Song) {
		if n > psMaxPerArtist {
			t.Errorf("%d songs by %s", n, a)
		}
	}
}

func TestPlaylistSuggestionsWithoutOutsideData(t *testing.T) {
	// Nothing similar: genre and the user's own sittings have to carry it.
	lib := &fakeLibrary{
		playlists: map[string][]string{"p": {"A-1"}},
		genre:     map[string]string{"A": "Folk", "G": "Folk", "M": "Metal"},
	}
	e := newRecEnv(t, lib, tuesday7pm)
	for _, day := range []int{2, 9} {
		at := tuesday7pm.AddDate(0, 0, -day)
		e.play("ann", "A-1", at)
		e.play("ann", "T-1", at.Add(5*time.Minute))
		e.play("bob", "A-1", at)
		e.play("bob", "Bobs-1", at.Add(5*time.Minute))
	}
	e.play("ann", "Once-1", tuesday7pm.AddDate(0, 0, -2).Add(8*time.Minute))
	got := artistsOf(e.call("ann", "getPlaylistSuggestions?id=p").PlaylistSuggestions.Song)
	if got["G"] == 0 || got["T"] == 0 {
		t.Errorf("want same genre and played-together songs, got %v", got)
	}
	if got["M"] != 0 || got["Once"] != 0 {
		t.Errorf("unrelated songs suggested: %v", got)
	}
	if got["Bobs"] != 0 {
		t.Error("another person's listening leaked into suggestions")
	}
}

func TestPlaylistSuggestionsEmptyAndMissing(t *testing.T) {
	lib := &fakeLibrary{playlists: map[string][]string{"empty": {}}, gone: map[string]bool{"Gone-1": true}}
	e := newRecEnv(t, lib, tuesday7pm)
	e.play("ann", "A-1", tuesday7pm.Add(-time.Hour))
	e.play("ann", "Gone-1", tuesday7pm.Add(-time.Hour))
	r := e.call("ann", "getPlaylistSuggestions?id=empty").PlaylistSuggestions
	if r.Basis != "recent" || len(r.Song) != 1 || r.Song[0].ID != "A-1" {
		t.Errorf("got %+v, want just A-1 from recent listening", r)
	}
	if r := e.call("ann", "getPlaylistSuggestions?id=nope"); r.Error == nil || r.Error.Code != 70 {
		t.Errorf("missing playlist: %+v", r)
	}
}

func TestDayParts(t *testing.T) {
	for _, c := range []struct{ at, id, name, until string }{
		{"2026-12-29T04:59", "2026-12-28-evening", "Monday", "2026-12-29T05:00"},
		{"2026-12-29T05:00", "2026-12-29-morning", "Tuesday", "2026-12-29T12:00"},
		{"2026-12-29T12:00", "2026-12-29-afternoon", "Tuesday", "2026-12-29T17:00"},
		{"2026-12-31T23:00", "2026-12-31-evening", "Thursday", "2027-01-01T05:00"},
	} {
		at, _ := time.Parse("2006-01-02T15:04", c.at)
		d := dayPartAt(at)
		if id := d.Day.Format("2006-01-02") + "-" + d.Part; id != c.id || d.Day.Weekday().String() != c.name || d.Until.Format("2006-01-02T15:04") != c.until {
			t.Errorf("%s: got %s %s until %s", c.at, id, d.Day.Weekday(), d.Until)
		}
	}
}

func TestDaylist(t *testing.T) {
	lib := &fakeLibrary{similar: map[string][]string{"Eve1": {"New"}, "Eve2": {"New", "Heard"}}}
	e := newRecEnv(t, lib, tuesday7pm)
	for d := 1; d <= 6; d++ {
		night, morning := tuesday7pm.AddDate(0, 0, -d), tuesday7pm.AddDate(0, 0, -d).Add(-11*time.Hour)
		for i := 1; i <= 3; i++ {
			e.play("ann", fmt.Sprintf("Eve%d-%d", i, d%3+1), night)
			e.play("ann", fmt.Sprintf("Morn%d-%d", i, d%3+1), morning)
		}
	}
	e.play("ann", "Heard-9", tuesday7pm.AddDate(0, 0, -60))

	r := e.call("ann", "getDaylist?count=15").Daylist
	if r.Name != "Tuesday evening" || r.ID != "2026-12-29-evening" {
		t.Errorf("got %q %q", r.Name, r.ID)
	}
	into, fresh := map[string]int{}, map[string]int{}
	for _, s := range r.Song {
		if s.Reason == "" {
			into[s.Artist[:3]]++
		} else {
			fresh[s.Artist]++
		}
	}
	if into["Eve"] != 9 || into["Mor"] != 0 {
		t.Errorf("evening should be made of evening songs, got %v", into)
	}
	if fresh["New"] == 0 || fresh["Heard"] != 0 {
		t.Errorf("new songs = %v, want New and not Heard", fresh)
	}

	// Same moment for a listener 13 hours ahead: Wednesday morning, morning songs.
	r = e.call("ann", "getDaylist?count=15&tz=780").Daylist
	if r.Name != "Wednesday morning" {
		t.Errorf("tz=780 got %q", r.Name)
	}

	// The list holds still until the part of the day changes.
	before := fmt.Sprint(e.call("ann", "getDaylist?count=15").Daylist.Song)
	e.play("ann", "Late-1", e.now)
	e.now = e.now.Add(2 * time.Hour)
	if after := fmt.Sprint(e.call("ann", "getDaylist?count=15").Daylist.Song); after != before {
		t.Error("daylist changed within the evening")
	}
	e.now = e.now.Add(12 * time.Hour)
	if r := e.call("ann", "getDaylist?count=15").Daylist; r.Name != "Wednesday morning" || fmt.Sprint(r.Song) == before {
		t.Errorf("daylist didn't move on: %q", r.Name)
	}
}

func TestDaylistFindsNewSongsWithoutOutsideData(t *testing.T) {
	lib := &fakeLibrary{noTop: true, genre: map[string]string{"G": "Folk", "M": "Metal"}}
	for i := 0; i < dlMinSongs; i++ {
		lib.genre[fmt.Sprintf("A%d", i)] = "Folk"
	}
	e := newRecEnv(t, lib, tuesday7pm)
	for i := 0; i < dlMinSongs; i++ {
		e.play("ann", fmt.Sprintf("A%d-1", i), tuesday7pm.Add(-time.Hour))
	}
	var fresh []recSong
	for _, s := range e.call("ann", "getDaylist").Daylist.Song {
		if s.Reason != "" {
			fresh = append(fresh, s)
			if s.Artist == "M" || strings.HasSuffix(s.ID, "-1") && s.Artist != "G" {
				t.Errorf("%s isn't a new song in the same genre", s.ID)
			}
		}
	}
	if len(fresh) == 0 {
		t.Error("no new songs")
	}
}

func TestDaylistNeedsHistory(t *testing.T) {
	e := newRecEnv(t, &fakeLibrary{}, tuesday7pm)
	for i := 0; i < dlMinSongs-1; i++ {
		e.play("ann", fmt.Sprintf("A%d-1", i), tuesday7pm.Add(-time.Hour))
	}
	if r := e.call("ann", "getDaylist").Daylist; len(r.Song) != 0 {
		t.Errorf("got %d songs from thin history", len(r.Song))
	}
	e.play("ann", "Z-1", tuesday7pm.Add(-time.Hour))
	if r := e.call("ann", "getDaylist").Daylist; len(r.Song) == 0 {
		t.Error("enough history but no daylist")
	}
}

func mixEnv(t *testing.T) *recEnv {
	e := newRecEnv(t, &fakeLibrary{gone: map[string]bool{"BobGone-1": true}}, tuesday7pm)
	at := tuesday7pm.AddDate(0, 0, -3)
	for i := 0; i < 30; i++ {
		e.play("Ann", fmt.Sprintf("Ann%d-1", i), at)
		e.play("bob", fmt.Sprintf("Bob%d-1", i), at)
	}
	e.play("Ann", "Shared-1", at)
	e.play("bob", "Shared-1", at)
	e.play("bob", "BobGone-1", at)
	e.play("cat", "Cat-1", at)
	return e
}

func TestMixLifecycle(t *testing.T) {
	e := mixEnv(t)
	if got := e.people("ann"); got != "bob,cat" {
		t.Fatalf("people = %q", got) // not herself, whatever the capitalisation
	}
	m := e.call("ann", "createMix?with=BOB").Mix
	if m.Partner != "bob" || m.Status != "waiting" {
		t.Fatalf("create = %+v", m)
	}
	path := func(p string) string { return fmt.Sprintf("%s?id=%d", p, m.ID) }

	if e.mixes("ann") != "bob:waiting" || e.mixes("bob") != "ann:invited" || e.mixes("cat") != "" {
		t.Errorf("mixes: %q %q %q", e.mixes("ann"), e.mixes("bob"), e.mixes("cat"))
	}
	if got := e.people("ann"); got != "cat" {
		t.Errorf("people after invite = %q", got)
	}
	// Nothing shows until it's accepted, and only the person asked can accept.
	for _, u := range []string{"ann", "bob"} {
		if r := e.call(u, path("getMix")); r.Error == nil || len(r.Mix.Song) != 0 {
			t.Errorf("%s saw a mix before it was accepted", u)
		}
	}
	for _, u := range []string{"ann", "cat"} {
		if r := e.call(u, path("answerMix")+"&accept=true"); r.Error == nil {
			t.Errorf("%s accepted someone else's invite", u)
		}
	}
	if r := e.call("bob", path("leaveMix")); r.Error == nil {
		t.Error("the person asked withdrew the invite, which would tell the sender")
	}
	if r := e.call("bob", path("answerMix")+"&accept=true"); r.Error != nil {
		t.Fatal("accept failed")
	}

	ann, bob := e.call("ann", path("getMix")).Mix, e.call("bob", path("getMix")).Mix
	if ann.Status != "active" || len(ann.Song) < 30 || len(ann.Song) != len(bob.Song) {
		t.Fatalf("sizes %d, %d", len(ann.Song), len(bob.Song))
	}
	flip := map[string]string{"me": "them", "them": "me", "both": "both"}
	n := map[string]int{}
	for i, s := range ann.Song {
		if bob.Song[i].ID != s.ID || bob.Song[i].From != flip[s.From] {
			t.Fatalf("song %d differs: %+v and %+v", i, s, bob.Song[i])
		}
		if want := map[string]string{"Ann": "me", "Bob": "them", "Sha": "both"}[s.Artist[:3]]; s.From != want {
			t.Errorf("%s is from %q, want %q", s.ID, s.From, want)
		}
		if s.ID == "BobGone-1" {
			t.Error("a song no longer in the library is in the mix")
		}
		n[s.From]++
	}
	if d := n["me"] - n["them"]; n["both"] != 1 || d < -2 || d > 2 {
		t.Errorf("lopsided: %v", n)
	}
	if r := e.call("cat", path("getMix")); r.Error == nil {
		t.Error("an outsider can read the mix")
	}
	if r := e.call("cat", path("leaveMix")); r.Error == nil {
		t.Error("an outsider can end the mix")
	}

	// Either can leave, and it goes for both, cached copy included.
	if r := e.call("bob", path("leaveMix")); r.Error != nil {
		t.Fatal("leave failed")
	}
	if r := e.call("ann", path("getMix")); r.Error == nil || e.mixes("ann") != "" || e.mixes("bob") != "" {
		t.Error("mix is still there after one person left")
	}
}

func TestMixDeclineIsQuiet(t *testing.T) {
	e := mixEnv(t)
	id := e.call("ann", "createMix?with=bob").Mix.ID
	e.call("bob", fmt.Sprintf("answerMix?id=%d&accept=false", id))
	if e.mixes("bob") != "" {
		t.Errorf("bob still sees it: %q", e.mixes("bob"))
	}
	if e.mixes("ann") != "bob:waiting" {
		t.Errorf("ann can tell: %q", e.mixes("ann"))
	}
	if r := e.call("ann", "createMix?with=bob"); r.Error == nil {
		t.Error("ann can ask again while the first is unanswered")
	}
	// If bob asks later, both have now said yes.
	if m := e.call("bob", "createMix?with=ann").Mix; m.Status != "active" {
		t.Errorf("bob asking ann = %+v", m)
	}
}

func TestMixInvitesCross(t *testing.T) {
	e := mixEnv(t)
	e.call("ann", "createMix?with=bob")
	if m := e.call("bob", "createMix?with=ann").Mix; m.Status != "active" {
		t.Errorf("asking someone who already asked: %+v", m)
	}
	if e.mixes("ann") != "bob:active" || e.mixes("bob") != "ann:active" {
		t.Errorf("mixes: %q %q", e.mixes("ann"), e.mixes("bob"))
	}
}

func TestMixRefusals(t *testing.T) {
	e := mixEnv(t)
	for _, who := range []string{"ann", "nobody", ""} {
		if r := e.call("ann", "createMix?with="+who); r.Error == nil {
			t.Errorf("invited %q", who)
		}
	}
	w := httptest.NewRecorder()
	e.mux.ServeHTTP(w, httptest.NewRequest("GET", "/rest/getMixPeople.view?u=ann&t=bad&s=x&f=json", nil))
	if !strings.Contains(w.Body.String(), `"code":40`) || strings.Contains(w.Body.String(), "bob") {
		t.Errorf("bad login got %s", w.Body.String())
	}
}
