package syncstate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"google.golang.org/protobuf/types/known/structpb"
)

// ---- fake Silo -------------------------------------------------------------

type fakeSilo struct {
	mu       sync.Mutex
	watched  map[string]map[string]bool // "user/profile" -> content ID
	position map[string]map[string]int  // "user/profile" -> content ID -> seconds
	minted   []string
}

var siloCatalog = map[string]map[string]any{
	"movie-tmdb-949":         {"content_id": "movie-tmdb-949", "type": "movie", "title": "Heat", "imdb_id": "tt0113277", "tmdb_id": 949},
	"movie-tmdb-348":         {"content_id": "movie-tmdb-348", "type": "movie", "title": "Alien", "tmdb_id": "348"},
	"series-tvdb-73244":      {"content_id": "series-tvdb-73244", "type": "series", "title": "The Office", "tvdb_id": "73244"},
	"episode-tvdb-73244-1-1": {"content_id": "episode-tvdb-73244-1-1", "type": "episode", "series_id": "series-tvdb-73244", "series_title": "The Office", "season_number": 1, "episode_number": 1},
}

func (f *fakeSilo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	path := strings.TrimPrefix(r.URL.Path, "/api/v2")
	js := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	if strings.HasPrefix(path, "/admin/") {
		if auth != "sa_admin" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case path == "/admin/users":
			js(map[string]any{"items": []any{map[string]any{"id": "1", "username": "kyle"}, map[string]any{"id": 5, "username": "pam"}}, "page": map[string]any{"has_more": false}})
		case path == "/admin/users/1/profiles":
			js(map[string]any{"items": []any{map[string]any{"id": "p1", "name": "Kyle", "is_primary": true}, map[string]any{"id": "p2", "name": "Kids"}}})
		case path == "/admin/users/5/profiles":
			js(map[string]any{"items": []any{map[string]any{"id": "p9", "name": "pam", "is_primary": true}}})
		case path == "/admin/api-keys" && r.Method == http.MethodPost:
			var body struct {
				UserID string   `json:"user_id"`
				Scopes []string `json:"scopes"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.minted = append(f.minted, body.UserID+":"+strings.Join(body.Scopes, ","))
			w.WriteHeader(http.StatusCreated)
			js(map[string]any{"api_key": map[string]any{"id": 9, "key": "sa_user_" + body.UserID}})
		case path == "/admin/catalog/items":
			var items []any
			for _, id := range r.URL.Query()["content_ids"] {
				if item, ok := siloCatalog[id]; ok {
					items = append(items, item)
				}
			}
			js(map[string]any{"items": items})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
		return
	}
	profile := r.Header.Get("X-Profile-Id")
	user := strings.TrimPrefix(auth, "sa_user_")
	if !strings.HasPrefix(auth, "sa_user_") || profile == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	who := user + "/" + profile
	if f.watched[who] == nil {
		f.watched[who], f.position[who] = map[string]bool{}, map[string]int{}
	}
	switch {
	case path == "/progress":
		var items []any
		if r.URL.Query().Get("status") == "completed" {
			for id := range f.watched[who] {
				items = append(items, map[string]any{"media_item_id": id, "completed": true, "updated_at": "2026-11-30T10:00:00Z", "duration_seconds": 3600})
			}
		} else {
			for id, pos := range f.position[who] {
				items = append(items, map[string]any{"media_item_id": id, "position_seconds": pos, "duration_seconds": 3600, "updated_at": "2026-11-30T10:00:00Z"})
			}
		}
		js(map[string]any{"items": items, "page": map[string]any{"has_more": false}})
	case strings.HasPrefix(path, "/watched/"):
		id := strings.TrimPrefix(path, "/watched/")
		if r.Method == http.MethodPost {
			f.watched[who][id] = true
		} else {
			delete(f.watched[who], id)
		}
		delete(f.position[who], id)
		w.WriteHeader(http.StatusNoContent)
	case path == "/sync/progress":
		var body struct {
			Items []struct {
				ID         string `json:"media_item_id"`
				PositionMS int64  `json:"position_ms"`
			} `json:"items"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, it := range body.Items {
			f.position[who][it.ID] = int(it.PositionMS / 1000)
		}
		js(map[string]any{"results": []any{}})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ---- fake Jellyfin -----------------------------------------------------------

type fakeJellyfin struct {
	mu       sync.Mutex
	broken   bool // item listings fail
	played   map[string]bool
	position map[string]int64 // ticks
}

var jfLibrary = []map[string]any{
	{"Id": "m1", "Name": "Heat", "Type": "Movie", "ProviderIds": map[string]string{"Imdb": "tt0113277", "Tmdb": "949"}, "RunTimeTicks": 36000000000},
	{"Id": "s1", "Name": "The Office", "Type": "Series", "ProviderIds": map[string]string{"Tvdb": "73244"}},
	{"Id": "e1", "Name": "Pilot", "Type": "Episode", "SeriesId": "s1", "SeriesName": "The Office", "ParentIndexNumber": 1, "IndexNumber": 1, "ProviderIds": map[string]string{"Tvdb": "110413"}},
	{"Id": "h1", "Name": "Vacation 2019", "Type": "Movie", "Path": "/media/home/Vacation 2019/Vacation 2019.mp4"},
}

func (f *fakeJellyfin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("X-Emby-Token") != "jf_key" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	js := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	switch {
	case r.URL.Path == "/Users":
		js([]any{map[string]any{"Id": "u1", "Name": "kyle"}})
	case r.URL.Path == "/Users/u1/Items":
		if f.broken {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var items []any
		for _, item := range jfLibrary {
			id := item["Id"].(string)
			if ids := q.Get("Ids"); ids != "" && !strings.Contains(","+ids+",", ","+id+",") {
				continue
			}
			if types := q.Get("IncludeItemTypes"); types != "" && !strings.Contains(types, item["Type"].(string)) {
				continue
			}
			if parent := q.Get("ParentId"); parent != "" && item["SeriesId"] != parent {
				continue
			}
			switch q.Get("Filters") {
			case "IsPlayed":
				if !f.played[id] {
					continue
				}
			case "IsResumable":
				if f.position[id] == 0 {
					continue
				}
			}
			copied := map[string]any{}
			for k, v := range item {
				copied[k] = v
			}
			copied["UserData"] = map[string]any{"Played": f.played[id], "PlaybackPositionTicks": f.position[id], "LastPlayedDate": "2026-11-30T09:00:00.0000000Z"}
			items = append(items, copied)
		}
		js(map[string]any{"Items": items, "TotalRecordCount": len(items)})
	case strings.HasPrefix(r.URL.Path, "/Users/u1/PlayedItems/"):
		id := strings.TrimPrefix(r.URL.Path, "/Users/u1/PlayedItems/")
		f.played[id] = r.Method == http.MethodPost
		delete(f.position, id)
		js(map[string]any{})
	case strings.HasPrefix(r.URL.Path, "/UserItems/"):
		w.WriteHeader(http.StatusNotFound) // an older Jellyfin: use the legacy route
	case strings.HasPrefix(r.URL.Path, "/Users/u1/Items/") && strings.HasSuffix(r.URL.Path, "/UserData"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/Users/u1/Items/"), "/UserData")
		var body struct {
			Ticks int64 `json:"PlaybackPositionTicks"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.position[id] = body.Ticks
		js(map[string]any{})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ---- fake Plex (server and plex.tv in one) ----------------------------------

type fakePlex struct {
	mu    sync.Mutex
	items map[string]*plexItem
}

type plexItem struct {
	key, kind, section, title, guid string
	show, file                      string
	season, episode                 int
	views                           int
	offset                          int64
}

func newFakePlexServer() *fakePlex {
	return &fakePlex{items: map[string]*plexItem{
		"10": {key: "10", kind: "movie", section: "1", title: "Heat", guid: "imdb://tt0113277"},
		"11": {key: "11", kind: "movie", section: "1", title: "Alien", guid: "tmdb://348"},
		"20": {key: "20", kind: "show", section: "2", title: "The Office", guid: "tvdb://73244"},
		"21": {key: "21", kind: "episode", section: "2", title: "Pilot", show: "20", season: 1, episode: 1},
		"12": {key: "12", kind: "movie", section: "1", title: "Vacation 2019", file: "/data/home/Vacation 2019/Vacation 2019.mkv"},
	}}
}

func (f *fakePlex) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	js := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"MediaContainer": v}) }
	token := r.Header.Get("X-Plex-Token")
	if r.URL.Path == "/identity" {
		js(map[string]any{"machineIdentifier": "machine-1"})
		return
	}
	if token != "plex_owner" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	q := r.URL.Query()
	asJSON := func(it *plexItem) map[string]any {
		m := map[string]any{"ratingKey": it.key, "type": it.kind, "title": it.title, "duration": 3600000}
		if it.guid != "" {
			m["Guid"] = []any{map[string]string{"id": it.guid}}
		}
		if it.file != "" {
			m["Media"] = []any{map[string]any{"Part": []any{map[string]string{"file": it.file}}}}
		}
		if it.views > 0 {
			m["viewCount"], m["lastViewedAt"] = it.views, 1764500000
		}
		if it.offset > 0 {
			m["viewOffset"] = it.offset
		}
		if it.kind == "episode" {
			m["grandparentRatingKey"], m["grandparentTitle"], m["parentIndex"], m["index"] = it.show, "The Office", it.season, it.episode
		}
		return m
	}
	switch {
	case r.URL.Path == "/api/v2/user":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "username": "kyle", "title": "Kyle"})
	case strings.HasSuffix(r.URL.Path, "/shared_servers"):
		w.Write([]byte(`<MediaContainer></MediaContainer>`))
	case r.URL.Path == "/api/home/users":
		w.Write([]byte(`<MediaContainer><User id="1" title="Kyle" username="kyle"/></MediaContainer>`))
	case r.URL.Path == "/library/sections":
		js(map[string]any{"Directory": []any{map[string]string{"key": "1", "type": "movie"}, map[string]string{"key": "2", "type": "show"}}})
	case strings.HasPrefix(r.URL.Path, "/library/sections/"):
		section := strings.Split(r.URL.Path, "/")[3]
		kind := map[string]string{"1": "movie", "2": "show", "4": "episode"}[q.Get("type")]
		var items []any
		for _, it := range f.items {
			if it.section == section && it.kind == kind {
				items = append(items, asJSON(it))
			}
		}
		js(map[string]any{"totalSize": len(items), "Metadata": items})
	case strings.HasSuffix(r.URL.Path, "/allLeaves"):
		show := strings.Split(r.URL.Path, "/")[3]
		var items []any
		for _, it := range f.items {
			if it.show == show {
				items = append(items, asJSON(it))
			}
		}
		js(map[string]any{"Metadata": items})
	case r.URL.Path == "/:/scrobble":
		f.items[q.Get("key")].views++
		f.items[q.Get("key")].offset = 0
	case r.URL.Path == "/:/unscrobble":
		f.items[q.Get("key")].views, f.items[q.Get("key")].offset = 0, 0
	case r.URL.Path == "/:/progress":
		ms, _ := strconv.ParseInt(q.Get("time"), 10, 64)
		f.items[q.Get("key")].offset = ms
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// ---- the runner, end to end --------------------------------------------------

type rig struct {
	t        *testing.T
	runner   *Runner
	silo     *fakeSilo
	jellyfin *fakeJellyfin
	plex     *fakePlex
	entries  []*pluginv1.ConfigEntry
	settings map[string]any
}

func entry(key string, value map[string]any) *pluginv1.ConfigEntry {
	s, _ := structpb.NewStruct(value)
	return &pluginv1.ConfigEntry{Key: key, Value: s}
}

func newRig(t *testing.T, people string) *rig {
	rg := &rig{t: t,
		silo:     &fakeSilo{watched: map[string]map[string]bool{}, position: map[string]map[string]int{}},
		jellyfin: &fakeJellyfin{played: map[string]bool{}, position: map[string]int64{}},
		plex:     newFakePlexServer(),
	}
	siloSrv, jfSrv, plexSrv := httptest.NewServer(rg.silo), httptest.NewServer(rg.jellyfin), httptest.NewServer(rg.plex)
	t.Cleanup(func() { siloSrv.Close(); jfSrv.Close(); plexSrv.Close() })
	// plex.tv is served by the same fake as the Plex server.
	rg.runner = &Runner{Store: &MemoryStore{}, SiloURL: siloSrv.URL, PlexTVURL: plexSrv.URL}
	rg.settings = map[string]any{
		"silo_api_key": "sa_admin",
		"plex_enabled": true, "plex_url": plexSrv.URL, "plex_api_key": "plex_owner",
		"jellyfin_enabled": true, "jellyfin_url": jfSrv.URL, "jellyfin_api_key": "jf_key",
		"people": people,
	}
	rg.entries = []*pluginv1.ConfigEntry{entry("settings", rg.settings)}
	return rg
}

func (rg *rig) sync() []PersonResult {
	rg.t.Helper()
	results, err := rg.runner.SyncAll(context.Background(), rg.entries)
	if err != nil {
		rg.t.Fatalf("SyncAll: %v", err)
	}
	for _, r := range results {
		if len(r.Errors) > 0 {
			rg.t.Fatalf("%s: %v", r.Person, r.Errors)
		}
	}
	return results
}

func TestRunnerSyncsSiloPlexJellyfinBothWays(t *testing.T) {
	rg := newRig(t, "kyle = plex:kyle, jellyfin:kyle")

	// Kyle watched Heat in Silo.
	rg.silo.watched["1/p1"] = map[string]bool{"movie-tmdb-949": true}
	rg.silo.position["1/p1"] = map[string]int{}
	rg.sync()
	if rg.plex.items["10"].views != 1 || !rg.jellyfin.played["m1"] {
		t.Fatalf("heat not synced: plex views=%d jellyfin=%v", rg.plex.items["10"].views, rg.jellyfin.played)
	}
	if len(rg.silo.minted) != 1 || rg.silo.minted[0] != "1:catalog:read,watch:read,watch:write" {
		t.Fatalf("minted keys = %v", rg.silo.minted)
	}

	// Unwatch in Plex reaches Silo and Jellyfin.
	rg.plex.items["10"].views = 0
	rg.sync()
	if rg.silo.watched["1/p1"]["movie-tmdb-949"] || rg.jellyfin.played["m1"] {
		t.Fatal("plex unwatch did not propagate")
	}

	// An episode watched in Jellyfin reaches Silo (by derived content ID)
	// and Plex (by show + season/episode).
	rg.jellyfin.played["e1"] = true
	rg.sync()
	if !rg.silo.watched["1/p1"]["episode-tvdb-73244-1-1"] || rg.plex.items["21"].views != 1 {
		t.Fatalf("episode not synced: silo=%v plex=%d", rg.silo.watched["1/p1"], rg.plex.items["21"].views)
	}

	// A resume point in Silo reaches Plex and Jellyfin (legacy route).
	rg.silo.position["1/p1"]["movie-tmdb-949"] = 600
	rg.sync()
	if rg.plex.items["10"].offset != 600000 || rg.jellyfin.position["m1"] != 600*10_000_000 {
		t.Fatalf("positions: plex=%d jellyfin=%d", rg.plex.items["10"].offset, rg.jellyfin.position["m1"])
	}

	// The key is minted once and reused.
	if len(rg.silo.minted) != 1 {
		t.Fatalf("minted again: %v", rg.silo.minted)
	}
}

func TestCheckConnectionListsNames(t *testing.T) {
	rg := newRig(t, "kyle > Kidz = plex:kyle\npam = jellyfin:pam")
	resp, _ := rg.runner.TestConfiguration(context.Background(), &pluginv1.TestConfigurationRequest{Config: rg.entries})
	msg := resp.GetMessage()
	for _, want := range []string{`no Silo profile "kyle › Kidz"`, "kyle › Kids", `no Jellyfin user "pam"`, "Jellyfin users: kyle"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("check message missing %q:\n%s", want, msg)
		}
	}
	rg.settings["people"] = "kyle = plex:kyle, jellyfin:kyle\nkyle › Kids = plex:Kyle\npam = jellyfin:kyle"
	rg.entries = []*pluginv1.ConfigEntry{entry("settings", rg.settings)}
	if resp, _ := rg.runner.TestConfiguration(context.Background(), &pluginv1.TestConfigurationRequest{Config: rg.entries}); !resp.GetOk() {
		t.Fatalf("valid settings failed: %s", resp.GetMessage())
	}
}

func TestCheckConnectionDryRunsReads(t *testing.T) {
	rg := newRig(t, "kyle = plex:kyle, jellyfin:kyle")
	check := func() *pluginv1.TestConfigurationResponse {
		resp, _ := rg.runner.TestConfiguration(context.Background(), &pluginv1.TestConfigurationRequest{Config: rg.entries})
		return resp
	}
	if resp := check(); !resp.GetOk() {
		t.Fatalf("healthy servers failed the check: %s", resp.GetMessage())
	}
	if len(rg.silo.minted) != 0 {
		t.Fatal("a check must not create Silo keys")
	}
	rg.jellyfin.broken = true
	resp := check()
	if resp.GetOk() || !strings.Contains(resp.GetMessage(), "Reading kyle's Jellyfin history") || !strings.Contains(resp.GetMessage(), "HTTP 500") {
		t.Fatalf("broken Jellyfin not reported: %v", resp)
	}
}

func TestRunReturnsAtOnceAndSyncsInBackground(t *testing.T) {
	rg := newRig(t, "kyle = plex:kyle, jellyfin:kyle")
	_ = rg.runner.Configure(context.Background(), rg.entries)
	rg.silo.watched["1/p1"] = map[string]bool{"movie-tmdb-949": true}
	rg.silo.position["1/p1"] = map[string]int{}

	// Silo gives a plugin task 10 seconds; Run must not do the sync itself.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	resp, err := rg.runner.Run(ctx, &pluginv1.RunScheduledTaskRequest{TaskKey: "sync"})
	if err != nil || time.Since(start) > 200*time.Millisecond || resp.GetOutput().AsMap()["status"] != "sync started" {
		t.Fatalf("Run took %v: %v %v", time.Since(start), resp, err)
	}
	rg.runner.Wait()
	rg.silo.mu.Lock()
	rg.plex.mu.Lock()
	views := rg.plex.items["10"].views
	rg.plex.mu.Unlock()
	rg.silo.mu.Unlock()
	if views != 1 {
		t.Fatal("the background sync did not run")
	}

	// The next run reports the previous one; a failure marks it failed.
	resp, err = rg.runner.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{})
	if err != nil || resp.GetOutput().AsMap()["previous"] == nil {
		t.Fatalf("second run = %v, %v", resp, err)
	}
	rg.runner.Wait()
	rg.jellyfin.mu.Lock()
	rg.jellyfin.broken = true
	rg.jellyfin.mu.Unlock()
	_, _ = rg.runner.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{})
	rg.runner.Wait()
	if _, err := rg.runner.Run(context.Background(), &pluginv1.RunScheduledTaskRequest{}); err == nil || !strings.Contains(err.Error(), "previous sync failed") {
		t.Fatalf("a failed sync was not reported: %v", err)
	}
	rg.runner.Wait()
}

func TestRunnerMatchesIDlessTitleByFile(t *testing.T) {
	rg := newRig(t, "kyle = plex:kyle, jellyfin:kyle")
	rg.sync()
	rg.plex.mu.Lock()
	rg.plex.items["12"].views = 1
	rg.plex.mu.Unlock()
	rg.sync()
	rg.jellyfin.mu.Lock()
	defer rg.jellyfin.mu.Unlock()
	if !rg.jellyfin.played["h1"] {
		t.Fatal("a home video with no IDs did not sync by file name")
	}
}

func TestRedirectsAreRefusedSoTokensStayPut(t *testing.T) {
	leaked := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Emby-Token") != "" {
			leaked = true
		}
	}))
	defer elsewhere.Close()
	redirecting := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusFound)
	}))
	defer redirecting.Close()
	jf, err := NewJellyfin(RemoteConfig{Enabled: true, URL: redirecting.URL, Key: "jf_key"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = jf.Accounts(context.Background())
	if err == nil || !strings.Contains(err.Error(), "redirected") || leaked {
		t.Fatalf("err = %v, leaked = %v", err, leaked)
	}
}
