package syncstate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/runtime"
)

// siloKeyScopes are what each per-account key may do: read the catalog and
// read and write that account's watch state. Nothing else.
var siloKeyScopes = []string{"catalog:read", "watch:read", "watch:write"}

const siloKeyLabel = "Sync State"

// Silo syncs Silo itself through its /api/v2, on loopback. The admin key
// lists people and reads the catalog; to act as a person it mints a key on
// that person's account (Silo refuses impersonation to API keys), stored
// encrypted in instance state and reused.
type Silo struct {
	adminKey string
	base     string // "" = ask the host
	store    Store
	http     *http.Client
	pace     *time.Ticker

	mu     sync.Mutex
	keys   map[string]string // account user ID -> minted key
	titles map[string]Title  // content ID -> title (stable, kept across runs)
	exists map[string]bool   // content ID -> present in catalog (per run)
	// files maps file keys to content IDs (per run, built on first need).
	files map[string]string
	// noPaths is set when Silo won't return file paths; file matching is
	// then skipped for Silo.
	noPaths bool
}

func NewSilo(adminKey, base string, store Store, client *http.Client) (*Silo, error) {
	if !strings.HasPrefix(adminKey, "sa_") {
		return nil, errors.New("enter a Silo API key (it starts with sa_)")
	}
	return &Silo{adminKey: adminKey, base: base, store: store, http: defaultClient(client),
		pace: time.NewTicker(time.Second / 15), titles: map[string]Title{}}, nil
}

func (s *Silo) Name() string { return "silo" }

func (s *Silo) BeginRun() {
	s.mu.Lock()
	s.exists, s.files = map[string]bool{}, nil
	s.mu.Unlock()
}

func (s *Silo) apiBase(ctx context.Context) (string, error) {
	if s.base != "" {
		return s.base, nil
	}
	host := runtime.Host()
	if host == nil {
		return "", errors.New("plugin host is not connected")
	}
	info, err := host.GetHostInfo(ctx)
	if err != nil {
		return "", err
	}
	if info.InternalBaseURL == "" {
		return "", errors.New("Silo did not report its API address")
	}
	s.base = strings.TrimRight(info.InternalBaseURL, "/")
	return s.base, nil
}

// call sends one request, paced under Silo's per-key rate limit.
func (s *Silo) call(ctx context.Context, key, profile, method, path string, query url.Values, body, out any) error {
	base, err := s.apiBase(ctx)
	if err != nil {
		return err
	}
	select {
	case <-s.pace.C:
	case <-ctx.Done():
		return ctx.Err()
	}
	u := base + "/api/v2" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	headers := map[string]string{"Authorization": "Bearer " + key}
	if profile != "" {
		headers["X-Profile-Id"] = profile
	}
	return doRequest(ctx, s.http, request{server: "Silo", method: method, url: u, body: body, headers: headers}, out)
}

type siloPage struct {
	Page struct {
		NextCursor string `json:"next_cursor"`
		HasMore    bool   `json:"has_more"`
	} `json:"page"`
}

// --- people -----------------------------------------------------------------

// Silo accounts are profiles: ID "userID/profileID", named "user" for a
// primary profile whose name matches, otherwise "user › profile".
func (s *Silo) Accounts(ctx context.Context) ([]Account, error) {
	type user struct {
		ID       flexString `json:"id"`
		Username string     `json:"username"`
		Enabled  *bool      `json:"enabled"`
	}
	var users []user
	cursor := ""
	for pages := 0; pages < 100; pages++ {
		q := url.Values{"limit": {"200"}}
		if cursor != "" {
			q.Set("cursor", cursor)
		}
		var page struct {
			siloPage
			Items []user `json:"items"`
		}
		if err := s.call(ctx, s.adminKey, "", http.MethodGet, "/admin/users", q, nil, &page); err != nil {
			if isStatus(err, http.StatusUnauthorized) || isStatus(err, http.StatusForbidden) {
				return nil, errors.New("Silo rejected the API key; it must be an unscoped key on an admin account (the Owner, to sync other admins)")
			}
			return nil, err
		}
		users = append(users, page.Items...)
		if !page.Page.HasMore || page.Page.NextCursor == "" {
			break
		}
		cursor = page.Page.NextCursor
	}
	var accounts []Account
	for _, u := range users {
		if u.Enabled != nil && !*u.Enabled {
			continue
		}
		var profiles struct {
			Items []struct {
				ID        flexString `json:"id"`
				Name      string     `json:"name"`
				IsPrimary bool       `json:"is_primary"`
			} `json:"items"`
		}
		if err := s.call(ctx, s.adminKey, "", http.MethodGet, "/admin/users/"+url.PathEscape(string(u.ID))+"/profiles", nil, nil, &profiles); err != nil {
			return nil, err
		}
		for _, p := range profiles.Items {
			full := u.Username + " › " + p.Name
			account := Account{ID: string(u.ID) + "/" + string(p.ID), Name: full}
			if p.IsPrimary || strings.EqualFold(p.Name, u.Username) {
				account.Name, account.Aliases = u.Username, []string{full}
			}
			accounts = append(accounts, account)
		}
	}
	sort.Slice(accounts, func(i, j int) bool { return strings.ToLower(accounts[i].Name) < strings.ToLower(accounts[j].Name) })
	return accounts, nil
}

func splitAccount(account Account) (userID, profileID string) {
	userID, profileID, _ = strings.Cut(account.ID, "/")
	return userID, profileID
}

// accountKey returns the key that acts for the account's user, minting one
// the first time.
func (s *Silo) accountKey(ctx context.Context, userID string, fresh bool) (string, error) {
	stateKey := "silokey:" + userID
	s.mu.Lock()
	cached := s.keys[userID]
	s.mu.Unlock()
	if cached != "" && !fresh {
		return cached, nil
	}
	if !fresh {
		if raw, found, err := s.store.Read(ctx, stateKey); err == nil && found && len(raw) > 0 {
			s.remember(userID, string(raw))
			return string(raw), nil
		}
	}
	var created map[string]any
	err := s.call(ctx, s.adminKey, "", http.MethodPost, "/admin/api-keys", nil, map[string]any{
		"label": siloKeyLabel, "user_id": userID, "scopes": siloKeyScopes,
	}, &created)
	if err != nil {
		if isStatus(err, http.StatusForbidden) {
			return "", errors.New("Silo would not create a Sync State key for an admin account; create the Silo API key on the Owner account")
		}
		return "", err
	}
	key := findKey(created)
	if key == "" {
		return "", errors.New("Silo created a key but did not return it")
	}
	if err := s.store.Write(ctx, stateKey, []byte(key)); err != nil {
		return "", err
	}
	s.remember(userID, key)
	return key, nil
}

// hasKey reports whether the account already has a Sync State key.
func (s *Silo) hasKey(ctx context.Context, userID string) bool {
	s.mu.Lock()
	cached := s.keys[userID]
	s.mu.Unlock()
	if cached != "" {
		return true
	}
	raw, found, err := s.store.Read(ctx, "silokey:"+userID)
	return err == nil && found && len(raw) > 0
}

// probeCatalog checks the admin catalog lookup the sync relies on.
func (s *Silo) probeCatalog(ctx context.Context) error {
	_, err := s.catalog(ctx, []string{"movie-tmdb-0"})
	return err
}

func (s *Silo) remember(userID, key string) {
	s.mu.Lock()
	if s.keys == nil {
		s.keys = map[string]string{}
	}
	s.keys[userID] = key
	s.mu.Unlock()
}

// findKey picks the secret out of a key-creation response, wherever the
// server nests it.
func findKey(value any) string {
	switch v := value.(type) {
	case string:
		if strings.HasPrefix(v, "sa_") {
			return v
		}
	case map[string]any:
		for _, field := range []string{"key", "api_key", "secret", "token"} {
			if s, ok := v[field].(string); ok && strings.HasPrefix(s, "sa_") {
				return s
			}
		}
		for _, nested := range v {
			if key := findKey(nested); key != "" {
				return key
			}
		}
	}
	return ""
}

// asProfile runs a call with the account's key, minting a new key once if
// the stored one was revoked.
func (s *Silo) asProfile(ctx context.Context, account Account, method, path string, query url.Values, body, out any) error {
	userID, profileID := splitAccount(account)
	key, err := s.accountKey(ctx, userID, false)
	if err != nil {
		return err
	}
	err = s.call(ctx, key, profileID, method, path, query, body, out)
	if isStatus(err, http.StatusUnauthorized) {
		if key, err = s.accountKey(ctx, userID, true); err != nil {
			return err
		}
		err = s.call(ctx, key, profileID, method, path, query, body, out)
	}
	return err
}

// --- state --------------------------------------------------------------------

type siloProgress struct {
	MediaItemID     string  `json:"media_item_id"`
	PositionSeconds float64 `json:"position_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	Completed       bool    `json:"completed"`
	UpdatedAt       string  `json:"updated_at"`
}

func (s *Silo) Read(ctx context.Context, account Account) ([]Record, error) {
	byID := map[string]*Record{}
	var order []string
	for _, status := range []string{"completed", "in_progress"} {
		cursor := ""
		for pages := 0; pages < 1000; pages++ {
			q := url.Values{"status": {status}, "limit": {"200"}}
			if cursor != "" {
				q.Set("cursor", cursor)
			}
			var page struct {
				siloPage
				Items []siloProgress `json:"items"`
			}
			if err := s.asProfile(ctx, account, http.MethodGet, "/progress", q, nil, &page); err != nil {
				return nil, err
			}
			for _, p := range page.Items {
				rec := byID[p.MediaItemID]
				if rec == nil {
					rec = &Record{Ref: p.MediaItemID}
					byID[p.MediaItemID] = rec
					order = append(order, p.MediaItemID)
				}
				at, _ := time.Parse(time.RFC3339Nano, p.UpdatedAt)
				rec.Duration = time.Duration(p.DurationSeconds * float64(time.Second))
				if p.Completed || status == "completed" {
					rec.Watched, rec.WatchedAt = true, at.UTC()
				} else if p.PositionSeconds > 0 {
					rec.Position = time.Duration(p.PositionSeconds * float64(time.Second))
					rec.PositionAt = at.UTC()
				}
			}
			if !page.Page.HasMore || page.Page.NextCursor == "" {
				break
			}
			cursor = page.Page.NextCursor
		}
	}
	if err := s.loadTitles(ctx, order); err != nil {
		return nil, err
	}
	records := make([]Record, 0, len(order))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range order {
		title, ok := s.titles[id]
		if !ok || !title.matchable() {
			continue
		}
		rec := *byID[id]
		rec.Title = title
		records = append(records, rec)
	}
	return records, nil
}

type siloCatalogItem struct {
	ContentID     string     `json:"content_id"`
	Type          string     `json:"type"`
	Title         string     `json:"title"`
	IMDB          string     `json:"imdb_id"`
	TMDB          flexString `json:"tmdb_id"`
	TVDB          flexString `json:"tvdb_id"`
	SeriesID      string     `json:"series_id"`
	SeriesTitle   string     `json:"series_title"`
	SeasonNumber  flexInt    `json:"season_number"`
	EpisodeNumber flexInt    `json:"episode_number"`
	Versions      []struct {
		FilePath string `json:"file_path"`
	} `json:"versions"`
}

func (c siloCatalogItem) ids() IDs {
	return IDs{IMDB: c.IMDB, TMDB: string(c.TMDB), TVDB: string(c.TVDB)}
}

// catalogPage reads one page of admin/catalog/items, with file paths unless
// Silo has refused them before. A refusal turns file paths off and retries.
func (s *Silo) catalogPage(ctx context.Context, q url.Values) ([]siloCatalogItem, string, error) {
	var page struct {
		siloPage
		Items []siloCatalogItem `json:"items"`
	}
	s.mu.Lock()
	paths := !s.noPaths
	s.mu.Unlock()
	if paths {
		q.Set("include_file_paths", "true")
	}
	err := s.call(ctx, s.adminKey, "", http.MethodGet, "/admin/catalog/items", q, nil, &page)
	if paths && (isStatus(err, http.StatusForbidden) || isStatus(err, http.StatusBadRequest) || isStatus(err, http.StatusUnprocessableEntity)) {
		s.mu.Lock()
		s.noPaths = true
		s.mu.Unlock()
		q.Del("include_file_paths")
		err = s.call(ctx, s.adminKey, "", http.MethodGet, "/admin/catalog/items", q, nil, &page)
	}
	if err != nil {
		return nil, "", err
	}
	next := ""
	if page.Page.HasMore {
		next = page.Page.NextCursor
	}
	return page.Items, next, nil
}

// catalog fetches catalog rows for content IDs, 200 at a time. Absent IDs
// are simply missing from the result.
func (s *Silo) catalog(ctx context.Context, ids []string) (map[string]siloCatalogItem, error) {
	out := map[string]siloCatalogItem{}
	for start := 0; start < len(ids); start += 200 {
		items, _, err := s.catalogPage(ctx, url.Values{"content_ids": ids[start:min(start+200, len(ids))]})
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			out[item.ContentID] = item
		}
	}
	return out, nil
}

func (c siloCatalogItem) withFiles(t Title) Title {
	for _, v := range c.Versions {
		t.addFile(v.FilePath)
	}
	return t
}

// fileIndex lists the whole movie and episode catalog with file paths, once
// per run and only when a title needs a file match.
func (s *Silo) fileIndex(ctx context.Context) (map[string]string, error) {
	s.mu.Lock()
	cached, off := s.files, s.noPaths
	s.mu.Unlock()
	if cached != nil || off {
		return cached, nil
	}
	files := map[string]string{}
	for _, kind := range []Kind{Movie, Episode} {
		typ := map[Kind]string{Movie: "movie", Episode: "episode"}[kind]
		cursor := ""
		for pages := 0; pages < 5000; pages++ {
			q := url.Values{"type": {typ}, "limit": {"200"}}
			if cursor != "" {
				q.Set("cursor", cursor)
			}
			items, next, err := s.catalogPage(ctx, q)
			if err != nil {
				return nil, err
			}
			for _, item := range items {
				for _, fk := range item.withFiles(Title{Kind: kind}).FileKeys() {
					files[fk] = item.ContentID
				}
			}
			if next == "" {
				break
			}
			cursor = next
		}
	}
	s.mu.Lock()
	s.files = files
	s.mu.Unlock()
	return files, nil
}

// loadTitles fills the title cache for content IDs not seen before.
func (s *Silo) loadTitles(ctx context.Context, ids []string) error {
	s.mu.Lock()
	var missing []string
	for _, id := range ids {
		if _, ok := s.titles[id]; !ok {
			missing = append(missing, id)
		}
	}
	s.mu.Unlock()
	items, err := s.catalog(ctx, missing)
	if err != nil {
		return err
	}
	var seriesWanted []string
	for _, item := range items {
		if item.Type == "episode" && item.SeriesID != "" {
			seriesWanted = append(seriesWanted, item.SeriesID)
		}
	}
	series, err := s.catalog(ctx, dedupe(seriesWanted))
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range missing {
		item, ok := items[id]
		if !ok {
			s.titles[id] = Title{} // not in the catalog: remember, skip
			continue
		}
		switch item.Type {
		case "movie":
			s.titles[id] = item.withFiles(Title{Kind: Movie, IDs: item.ids(), Name: item.Title})
		case "episode":
			s.titles[id] = item.withFiles(Title{Kind: Episode, IDs: item.ids(), Series: series[item.SeriesID].ids(),
				Season: int(item.SeasonNumber), Episode: int(item.EpisodeNumber),
				Name: item.SeriesTitle + " " + seLabel(int(item.SeasonNumber), int(item.EpisodeNumber))})
		default:
			s.titles[id] = Title{}
		}
	}
	return nil
}

// candidates are the content IDs Silo would give a title: movies prefer
// TMDB, then IMDb, then TVDB; series and episodes prefer TVDB, TMDB, IMDb.
func candidates(t Title) []string {
	var out []string
	switch t.Kind {
	case Movie:
		for _, p := range [][2]string{{"tmdb", t.IDs.TMDB}, {"imdb", t.IDs.IMDB}, {"tvdb", t.IDs.TVDB}} {
			if p[1] != "" {
				out = append(out, "movie-"+p[0]+"-"+p[1])
			}
		}
	case Episode:
		for _, p := range [][2]string{{"tvdb", t.Series.TVDB}, {"tmdb", t.Series.TMDB}, {"imdb", t.Series.IMDB}} {
			if p[1] != "" {
				out = append(out, fmt.Sprintf("episode-%s-%s-%d-%d", p[0], p[1], t.Season, t.Episode))
			}
		}
	}
	return out
}

func (s *Silo) Resolve(ctx context.Context, _ Account, titles []Title) (map[int]string, error) {
	var check []string
	s.mu.Lock()
	for _, t := range titles {
		for _, id := range candidates(t) {
			if _, known := s.exists[id]; !known {
				check = append(check, id)
			}
		}
	}
	s.mu.Unlock()
	found, err := s.catalog(ctx, dedupe(check))
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range check {
		_, ok := found[id]
		s.exists[id] = ok
	}
	out := map[int]string{}
	needFiles := false
	for i, t := range titles {
		for _, id := range candidates(t) {
			if s.exists[id] {
				out[i] = id
				break
			}
		}
		if _, ok := out[i]; !ok && len(t.Files) > 0 {
			needFiles = true
		}
	}
	if !needFiles {
		return out, nil
	}
	// No ID match: fall back to the file name.
	s.mu.Unlock()
	files, err := s.fileIndex(ctx)
	s.mu.Lock()
	if err != nil {
		return nil, err
	}
	for i, t := range titles {
		if _, ok := out[i]; ok {
			continue
		}
		for _, fk := range t.FileKeys() {
			if id := files[fk]; id != "" {
				out[i] = id
				break
			}
		}
	}
	return out, nil
}

// MarkWatched records a play. Silo stamps it with the time it arrives.
func (s *Silo) MarkWatched(ctx context.Context, account Account, ref string, _ time.Time) error {
	return s.asProfile(ctx, account, http.MethodPost, "/watched/"+url.PathEscape(ref), nil, nil, nil)
}

// MarkUnwatched clears the watched state and position; history is kept.
func (s *Silo) MarkUnwatched(ctx context.Context, account Account, ref string) error {
	return s.asProfile(ctx, account, http.MethodDelete, "/watched/"+url.PathEscape(ref), nil, nil, nil)
}

func (s *Silo) SetPosition(ctx context.Context, account Account, ref string, position, duration time.Duration) error {
	item := map[string]any{"media_item_id": ref, "position_ms": position.Milliseconds(), "force_overwrite": true}
	if duration > 0 {
		item["duration_ms"] = duration.Milliseconds()
	}
	var result json.RawMessage
	return s.asProfile(ctx, account, http.MethodPost, "/sync/progress", nil, map[string]any{"items": []any{item}}, &result)
}

func dedupe(values []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range values {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// flexString accepts IDs sent as JSON strings or numbers.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	text := strings.TrimSpace(string(data))
	if text == "null" {
		*f = ""
		return nil
	}
	*f = flexString(strings.Trim(text, `"`))
	return nil
}
