package syncstate

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// memEndpoint is an in-memory server: a library of titles and one person's
// state, with every write recorded.
type memEndpoint struct {
	name    string
	library map[string]Title  // ref -> title
	state   map[string]Record // ref -> state
	writes  []string
	failOn  string // ref whose writes fail
	now     func() time.Time
}

func newMem(name string, now func() time.Time, titles ...Title) *memEndpoint {
	m := &memEndpoint{name: name, library: map[string]Title{}, state: map[string]Record{}, now: now}
	for i, t := range titles {
		m.library[fmt.Sprintf("%s-%d", name, i)] = t
	}
	return m
}

func (m *memEndpoint) refOf(t Title) string {
	want := map[string]bool{}
	for _, k := range t.Keys() {
		want[k] = true
	}
	for ref, lt := range m.library {
		for _, k := range lt.Keys() {
			if want[k] {
				return ref
			}
		}
	}
	// Then by file name, as the real servers fall back to.
	for _, k := range t.FileKeys() {
		want[k] = true
	}
	for ref, lt := range m.library {
		for _, k := range lt.FileKeys() {
			if want[k] {
				return ref
			}
		}
	}
	return ""
}

func (m *memEndpoint) watch(t Title, at time.Time) {
	ref := m.refOf(t)
	m.state[ref] = Record{Title: m.library[ref], Ref: ref, Watched: true, WatchedAt: at}
}

func (m *memEndpoint) unwatch(t Title) { delete(m.state, m.refOf(t)) }

func (m *memEndpoint) watched(t Title) bool { return m.state[m.refOf(t)].Watched }

func (m *memEndpoint) Name() string { return m.name }
func (m *memEndpoint) Accounts(context.Context) ([]Account, error) {
	return []Account{{ID: "1", Name: "kyle"}}, nil
}
func (m *memEndpoint) Read(context.Context, Account) ([]Record, error) {
	var out []Record
	for _, r := range m.state {
		out = append(out, r)
	}
	return out, nil
}
func (m *memEndpoint) Resolve(_ context.Context, _ Account, titles []Title) (map[int]string, error) {
	out := map[int]string{}
	for i, t := range titles {
		if ref := m.refOf(t); ref != "" {
			out[i] = ref
		}
	}
	return out, nil
}
func (m *memEndpoint) write(kind, ref string) error {
	if ref == m.failOn {
		return errors.New("boom")
	}
	m.writes = append(m.writes, kind+":"+ref)
	return nil
}
func (m *memEndpoint) MarkWatched(_ context.Context, _ Account, ref string, _ time.Time) error {
	if err := m.write("watch", ref); err != nil {
		return err
	}
	m.state[ref] = Record{Title: m.library[ref], Ref: ref, Watched: true, WatchedAt: m.now()}
	return nil
}
func (m *memEndpoint) MarkUnwatched(_ context.Context, _ Account, ref string) error {
	if err := m.write("unwatch", ref); err != nil {
		return err
	}
	delete(m.state, ref)
	return nil
}
func (m *memEndpoint) SetPosition(_ context.Context, _ Account, ref string, pos, dur time.Duration) error {
	if err := m.write("position", ref); err != nil {
		return err
	}
	m.state[ref] = Record{Title: m.library[ref], Ref: ref, Position: pos, Duration: dur, PositionAt: m.now()}
	return nil
}

var (
	heat  = Title{Kind: Movie, IDs: IDs{IMDB: "tt0113277", TMDB: "949"}, Name: "Heat"}
	alien = Title{Kind: Movie, IDs: IDs{TMDB: "348"}, Name: "Alien"}
	pilot = Title{Kind: Episode, Series: IDs{TVDB: "73244"}, Season: 1, Episode: 1, Name: "Office S01E01"}
)

type world struct {
	t      *testing.T
	clock  time.Time
	engine *Engine
	eps    []*memEndpoint
}

func newWorld(t *testing.T) *world {
	w := &world{t: t, clock: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	now := func() time.Time { return w.clock }
	w.engine = &Engine{Store: &MemoryStore{}, Now: now}
	// The Plex library spells the episode with a different series ID set,
	// as servers often do; the TVDB ID is shared.
	plexPilot := pilot
	plexPilot.Series = IDs{TVDB: "73244", IMDB: "tt0386676"}
	w.eps = []*memEndpoint{
		newMem("silo", now, heat, alien, pilot),
		newMem("plex", now, heat, alien, plexPilot),
		newMem("jellyfin", now, heat, pilot), // no Alien here
	}
	return w
}

func (w *world) sync(firstSync string) PersonResult {
	w.t.Helper()
	var bindings []Binding
	for _, ep := range w.eps {
		bindings = append(bindings, Binding{Endpoint: ep, Account: Account{ID: "1"}})
	}
	res := w.engine.SyncPerson(context.Background(), "1/p1", bindings, firstSync, true)
	w.clock = w.clock.Add(5 * time.Minute)
	return res
}

func (w *world) ep(name string) *memEndpoint {
	for _, ep := range w.eps {
		if ep.name == name {
			return ep
		}
	}
	return nil
}

func TestFirstSyncMergeUnionsWithoutUnwatching(t *testing.T) {
	w := newWorld(t)
	w.ep("silo").watch(heat, w.clock.Add(-time.Hour))
	w.ep("plex").watch(pilot, w.clock.Add(-2*time.Hour))
	res := w.sync(FirstSyncMerge)
	if len(res.Errors) > 0 {
		t.Fatal(res.Errors)
	}
	for _, name := range []string{"silo", "plex", "jellyfin"} {
		if !w.ep(name).watched(heat) || !w.ep(name).watched(pilot) {
			t.Fatalf("%s missing merged watches: %v", name, w.ep(name).state)
		}
	}
	// Heat goes to Plex and Jellyfin; the pilot to Silo and Jellyfin.
	if res.Watched != 4 {
		t.Fatalf("watched writes = %d", res.Watched)
	}
}

func TestFirstSyncSourceMakesOthersMatch(t *testing.T) {
	w := newWorld(t)
	w.ep("plex").watch(heat, w.clock)
	w.ep("silo").watch(alien, w.clock) // not on Plex: must be unwatched
	w.sync("plex")
	if !w.ep("silo").watched(heat) || w.ep("silo").watched(alien) || !w.ep("jellyfin").watched(heat) {
		t.Fatalf("silo=%v jellyfin=%v", w.ep("silo").state, w.ep("jellyfin").state)
	}
}

func TestUnwatchPropagatesEverywhere(t *testing.T) {
	w := newWorld(t)
	w.ep("silo").watch(heat, w.clock)
	w.sync(FirstSyncMerge)
	if !w.ep("plex").watched(heat) || !w.ep("jellyfin").watched(heat) {
		t.Fatal("setup: heat should be watched everywhere")
	}
	w.ep("silo").unwatch(heat)
	res := w.sync(FirstSyncMerge)
	if w.ep("plex").watched(heat) || w.ep("jellyfin").watched(heat) || res.Unwatched != 2 {
		t.Fatalf("unwatch did not propagate: %+v", res)
	}
	// And the other way: unwatch in Plex reaches Silo after a re-watch.
	w.ep("jellyfin").watch(heat, w.clock)
	w.sync(FirstSyncMerge)
	w.ep("plex").unwatch(heat)
	w.sync(FirstSyncMerge)
	if w.ep("silo").watched(heat) || w.ep("jellyfin").watched(heat) {
		t.Fatal("plex unwatch did not reach silo and jellyfin")
	}
}

func TestNoEchoAfterOwnWrites(t *testing.T) {
	w := newWorld(t)
	w.ep("silo").watch(heat, w.clock)
	w.sync(FirstSyncMerge)
	for _, ep := range w.eps {
		ep.writes = nil
	}
	res := w.sync(FirstSyncMerge)
	for _, ep := range w.eps {
		if len(ep.writes) != 0 {
			t.Fatalf("%s got echo writes %v (%+v)", ep.name, ep.writes, res)
		}
	}
}

func TestNewestChangeWins(t *testing.T) {
	w := newWorld(t)
	w.ep("silo").watch(heat, w.clock)
	w.sync(FirstSyncMerge)
	// Silo unwatches (detected now); Plex shows a play from an hour ago,
	// which is older than the unwatch, so the unwatch wins.
	w.ep("silo").unwatch(heat)
	w.ep("plex").unwatch(heat)
	w.ep("plex").watch(heat, w.clock.Add(-time.Hour))
	w.sync(FirstSyncMerge)
	if w.ep("plex").watched(heat) || w.ep("jellyfin").watched(heat) {
		t.Fatalf("newer unwatch should win: plex=%v", w.ep("plex").state)
	}
}

func TestEpisodesMatchAcrossDifferentIDSets(t *testing.T) {
	w := newWorld(t)
	w.sync(FirstSyncMerge)
	w.ep("plex").watch(pilot, w.clock)
	w.sync(FirstSyncMerge)
	if !w.ep("silo").watched(pilot) || !w.ep("jellyfin").watched(pilot) {
		t.Fatal("episode did not match across servers")
	}
}

func TestMissingTitleSyncsOnceAdded(t *testing.T) {
	w := newWorld(t)
	w.sync(FirstSyncMerge)
	w.ep("silo").watch(alien, w.clock) // Jellyfin has no Alien
	res := w.sync(FirstSyncMerge)
	if res.Missing != 1 || len(res.Errors) != 0 || !w.ep("plex").watched(alien) {
		t.Fatalf("result = %+v", res)
	}
	// Still missing: retried, counted again, no duplicate write to Plex.
	plex := w.ep("plex")
	plex.writes = nil
	if res = w.sync(FirstSyncMerge); res.Missing != 1 || len(plex.writes) != 0 {
		t.Fatalf("retry run = %+v, plex writes %v", res, plex.writes)
	}
	// Jellyfin adds Alien: the old watch now reaches it.
	jf := w.ep("jellyfin")
	jf.library["jellyfin-new"] = alien
	if res = w.sync(FirstSyncMerge); res.Missing != 0 || !jf.watched(alien) {
		t.Fatalf("after adding the title = %+v", res)
	}
	// And it settles: nothing pending, nothing written.
	jf.writes, plex.writes = nil, nil
	if res = w.sync(FirstSyncMerge); res.Missing != 0 || len(jf.writes)+len(plex.writes) != 0 {
		t.Fatalf("did not settle: %+v", res)
	}
}

func TestMissingTitleStillLosesToNewerUnwatch(t *testing.T) {
	w := newWorld(t)
	w.sync(FirstSyncMerge)
	w.ep("plex").watch(alien, w.clock.Add(-time.Hour)) // pending for Jellyfin
	w.sync(FirstSyncMerge)
	w.ep("silo").unwatch(alien) // newer than the pending watch
	w.sync(FirstSyncMerge)
	if w.ep("plex").watched(alien) {
		t.Fatal("a pending older watch beat a newer unwatch")
	}
}

func TestFailedWriteIsRetriedNextRun(t *testing.T) {
	w := newWorld(t)
	w.sync(FirstSyncMerge)
	plex := w.ep("plex")
	plex.failOn = plex.refOf(heat)
	w.ep("silo").watch(heat, w.clock)
	res := w.sync(FirstSyncMerge)
	if len(res.Errors) == 0 || plex.watched(heat) {
		t.Fatalf("expected a failed write: %+v", res)
	}
	plex.failOn = ""
	w.sync(FirstSyncMerge)
	if !plex.watched(heat) {
		t.Fatal("failed write was not retried")
	}
}

func TestPositionsSyncAndRewatchIsNotUnwatch(t *testing.T) {
	w := newWorld(t)
	w.sync(FirstSyncMerge)
	silo := w.ep("silo")
	ref := silo.refOf(alien)
	silo.state[ref] = Record{Title: alien, Ref: ref, Position: 20 * time.Minute, Duration: time.Hour, PositionAt: w.clock}
	w.sync(FirstSyncMerge)
	if got := w.ep("plex").state[w.ep("plex").refOf(alien)].Position; got != 20*time.Minute {
		t.Fatalf("plex position = %v", got)
	}
	// Watched everywhere, then a rewatch starts in Silo: watched flag
	// drops but a position remains. That is not an unwatch.
	silo.watch(alien, w.clock)
	w.sync(FirstSyncMerge)
	silo.state[ref] = Record{Title: alien, Ref: ref, Position: 5 * time.Minute, Duration: time.Hour, PositionAt: w.clock}
	w.sync(FirstSyncMerge)
	if !w.ep("plex").watched(alien) {
		t.Fatal("a rewatch in Silo unwatched Plex")
	}
}

func TestSnapshotRoundTripAndChunking(t *testing.T) {
	store := &MemoryStore{}
	snap := &Snapshot{TakenAt: time.Unix(1, 0).UTC(), Endpoints: map[string]map[string]Record{"silo": {}}}
	// Incompressible-ish data well over one chunk.
	for i := 0; i < 20000; i++ {
		ref := fmt.Sprintf("ref-%d-%x", i, i*2654435761)
		snap.Endpoints["silo"][ref] = Record{Ref: ref, Watched: true, Title: Title{Kind: Movie, IDs: IDs{IMDB: fmt.Sprintf("tt%09d", i*7919)}}}
	}
	ctx := context.Background()
	for round := 0; round < 2; round++ { // second save uses the other slot
		if err := saveSnapshot(ctx, store, "p", snap); err != nil {
			t.Fatal(err)
		}
		got, err := loadSnapshot(ctx, store, "p")
		if err != nil || len(got.Endpoints["silo"]) != 20000 {
			t.Fatalf("round %d: %v, %d records", round, err, len(got.Endpoints["silo"]))
		}
	}
	meta, _, _ := store.Read(ctx, snapshotKey("p"))
	if !strings.HasPrefix(string(meta), "b:") {
		t.Fatalf("pointer = %q, want slot b after two saves", meta)
	}
}

func TestParsePeople(t *testing.T) {
	people, err := ParsePeople("# comment\nkyle = plex:kyle, jellyfin:kyle\n\nkyle > Kids = plex:Kids\n")
	if err != nil || len(people) != 2 || people[1].Silo != "kyle › Kids" || people[0].Remotes["jellyfin"] != "kyle" {
		t.Fatalf("people = %+v, %v", people, err)
	}
	_, err = ParsePeople("kyle = plex:kyle\nkyle = emby:k\nbob\nann = sonarr:x")
	for _, want := range []string{"already on line 1", "line 3", "sonarr:x"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("error %v should mention %q", err, want)
		}
	}
}

func TestFileTail(t *testing.T) {
	cases := []struct {
		path string
		kind Kind
		want string
	}{
		{"/data/movies/Heat (1995)/Heat (1995).mkv", Movie, "heat (1995)/heat (1995)"},
		{`D:\Media\Movies\Heat (1995)\Heat (1995).MP4`, Movie, "heat (1995)/heat (1995)"},
		{"/media/tv/The Office/Season 01/The Office - S01E01.mkv", Episode, "the office/season 01/the office - s01e01"},
		{"/x/a.b", Movie, ""}, // too short to be a safe key
	}
	for _, c := range cases {
		if got := fileTail(c.path, c.kind); got != c.want {
			t.Errorf("fileTail(%q) = %q, want %q", c.path, got, c.want)
		}
	}
}

func TestGroupTitlesFileFallback(t *testing.T) {
	file := func(t Title, path string) Title { t.addFile(path); return t }
	// Same file, numbered differently by two servers: one title.
	tvdbNumbering := file(Title{Kind: Episode, Series: IDs{TVDB: "1"}, Season: 1, Episode: 13}, "/a/Show/Season 1/Show 13.mkv")
	tmdbNumbering := file(Title{Kind: Episode, Series: IDs{TVDB: "1"}, Season: 2, Episode: 1}, "/b/Show/Season 1/Show 13.mkv")
	// Same file name, different shows: never joined.
	otherShow := file(Title{Kind: Episode, Series: IDs{TVDB: "2"}, Season: 1, Episode: 1}, "/c/Show/Season 1/Show 13.mkv")
	// No IDs at all: joined by file.
	noIDs := file(Title{Kind: Movie}, "/d/Home/Vacation 2019.mkv")
	noIDs2 := file(Title{Kind: Movie}, "/e/Home/Vacation 2019.mp4")
	u := groupTitles([]Title{tvdbNumbering, tmdbNumbering, otherShow, noIDs, noIDs2})
	g := func(t Title) string { return u.group(t.allKeys()) }
	if g(tvdbNumbering) == "" || g(tvdbNumbering) != g(tmdbNumbering) {
		t.Fatal("differently numbered copies of one file were not joined")
	}
	if g(otherShow) == g(tvdbNumbering) {
		t.Fatal("a different show was joined by file name")
	}
	if g(noIDs) == "" || g(noIDs) != g(noIDs2) {
		t.Fatal("ID-less titles with the same file were not joined")
	}
}

func TestFileMatchSyncsDifferentlyNumberedEpisode(t *testing.T) {
	w := newWorld(t)
	silo, plex := w.ep("silo"), w.ep("plex")
	// Plex numbers the anime episode S02E01, Silo S01E13; same file.
	plexEp := Title{Kind: Episode, Series: IDs{TVDB: "999"}, Season: 2, Episode: 1, Name: "Anime"}
	plexEp.addFile("/data/tv/Anime/Season 01/Anime - 13.mkv")
	siloEp := Title{Kind: Episode, Series: IDs{TVDB: "999"}, Season: 1, Episode: 13, Name: "Anime"}
	siloEp.addFile("/mnt/tv/Anime/Season 01/Anime - 13.mkv")
	plex.library["plex-anime"], silo.library["silo-anime"] = plexEp, siloEp
	w.sync(FirstSyncMerge)
	plex.state["plex-anime"] = Record{Title: plexEp, Ref: "plex-anime", Watched: true, WatchedAt: w.clock}
	w.sync(FirstSyncMerge)
	if !silo.state["silo-anime"].Watched {
		t.Fatal("file-matched episode did not sync")
	}
}
