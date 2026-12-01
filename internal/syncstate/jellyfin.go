package syncstate

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// A Jellyfin/Emby tick is 100 ns.
const nanosPerTick = 100

// Jellyfin syncs a Jellyfin or Emby server, which share most of their API.
// An admin API key acts for every user.
type Jellyfin struct {
	name string // "jellyfin" or "emby"
	base string
	key  string
	http *http.Client

	mu      sync.Mutex
	indexes map[string]*jfIndex // per user: libraries can differ
}

func NewJellyfin(cfg RemoteConfig, client *http.Client) (*Jellyfin, error) {
	return newJellyfinFlavor("jellyfin", "Jellyfin", cfg, client)
}

func NewEmby(cfg RemoteConfig, client *http.Client) (*Jellyfin, error) {
	return newJellyfinFlavor("emby", "Emby", cfg, client)
}

func newJellyfinFlavor(name, label string, cfg RemoteConfig, client *http.Client) (*Jellyfin, error) {
	base, err := baseURL(label, cfg.URL)
	if err != nil {
		return nil, err
	}
	if cfg.Key == "" {
		return nil, errors.New("enter the " + label + " API key")
	}
	return &Jellyfin{name: name, base: base, key: cfg.Key, http: defaultClient(client)}, nil
}

func (j *Jellyfin) Name() string { return j.name }

func (j *Jellyfin) label() string {
	if j.name == "emby" {
		return "Emby"
	}
	return "Jellyfin"
}

func (j *Jellyfin) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	u := j.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return doRequest(ctx, j.http, request{server: j.label(), method: method, url: u, body: body,
		headers: map[string]string{"X-Emby-Token": j.key}}, out)
}

type jfItem struct {
	ID                string            `json:"Id"`
	Name              string            `json:"Name"`
	Type              string            `json:"Type"`
	ProviderIDs       map[string]string `json:"ProviderIds"`
	Path              string            `json:"Path"`
	SeriesID          string            `json:"SeriesId"`
	SeriesName        string            `json:"SeriesName"`
	ParentIndexNumber flexInt           `json:"ParentIndexNumber"`
	IndexNumber       flexInt           `json:"IndexNumber"`
	RunTimeTicks      flexInt           `json:"RunTimeTicks"`
	UserData          struct {
		Played                bool    `json:"Played"`
		PlaybackPositionTicks flexInt `json:"PlaybackPositionTicks"`
		LastPlayedDate        string  `json:"LastPlayedDate"`
	} `json:"UserData"`
}

type jfItems struct {
	Items            []jfItem `json:"Items"`
	TotalRecordCount int      `json:"TotalRecordCount"`
}

func providerIDs(raw map[string]string) IDs {
	var ids IDs
	for k, v := range raw {
		ids.set(k, v)
	}
	return ids
}

func (j *Jellyfin) Accounts(ctx context.Context) ([]Account, error) {
	var users []struct {
		ID   string `json:"Id"`
		Name string `json:"Name"`
	}
	if err := j.call(ctx, http.MethodGet, "/Users", nil, nil, &users); err != nil {
		return nil, err
	}
	accounts := make([]Account, 0, len(users))
	for _, u := range users {
		accounts = append(accounts, Account{ID: u.ID, Name: u.Name})
	}
	sort.Slice(accounts, func(a, b int) bool { return strings.ToLower(accounts[a].Name) < strings.ToLower(accounts[b].Name) })
	return accounts, nil
}

// items pages through a user's items.
func (j *Jellyfin) items(ctx context.Context, userID string, query url.Values) ([]jfItem, error) {
	var all []jfItem
	for start := 0; ; {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		q.Set("StartIndex", strconv.Itoa(start))
		q.Set("Limit", "500")
		var page jfItems
		if err := j.call(ctx, http.MethodGet, "/Users/"+url.PathEscape(userID)+"/Items", q, nil, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		start += len(page.Items)
		if len(page.Items) == 0 || start >= page.TotalRecordCount {
			return all, nil
		}
	}
}

func (j *Jellyfin) Read(ctx context.Context, account Account) ([]Record, error) {
	base := url.Values{
		"Recursive": {"true"}, "IncludeItemTypes": {"Movie,Episode"},
		"Fields": {"ProviderIds,Path"}, "EnableUserData": {"true"},
	}
	byID := map[string]jfItem{}
	for _, filter := range []string{"IsPlayed", "IsResumable"} {
		q := url.Values{}
		for k, v := range base {
			q[k] = v
		}
		q.Set("Filters", filter)
		items, err := j.items(ctx, account.ID, q)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			byID[item.ID] = item
		}
	}
	seriesIDs, err := j.seriesIDs(ctx, account.ID, byID)
	if err != nil {
		return nil, err
	}
	records := make([]Record, 0, len(byID))
	for _, item := range byID {
		title := j.title(item, seriesIDs[item.SeriesID])
		if !title.matchable() {
			continue
		}
		rec := Record{Title: title, Ref: item.ID, Duration: time.Duration(item.RunTimeTicks) * nanosPerTick}
		at := parseJFTime(item.UserData.LastPlayedDate)
		if item.UserData.Played {
			rec.Watched, rec.WatchedAt = true, at
		}
		if item.UserData.PlaybackPositionTicks > 0 {
			rec.Position = time.Duration(item.UserData.PlaybackPositionTicks) * nanosPerTick
			rec.PositionAt = at
		}
		records = append(records, rec)
	}
	return records, nil
}

func (j *Jellyfin) title(item jfItem, series IDs) Title {
	t := Title{Kind: Movie, IDs: providerIDs(item.ProviderIDs), Name: item.Name}
	if item.Type == "Episode" {
		t = Title{Kind: Episode, IDs: providerIDs(item.ProviderIDs), Series: series,
			Season: int(item.ParentIndexNumber), Episode: int(item.IndexNumber), Name: item.SeriesName + " " + seLabel(int(item.ParentIndexNumber), int(item.IndexNumber))}
	}
	t.addFile(item.Path)
	return t
}

// seriesIDs looks up the external IDs of the series the episodes belong to.
func (j *Jellyfin) seriesIDs(ctx context.Context, userID string, items map[string]jfItem) (map[string]IDs, error) {
	wanted := map[string]bool{}
	for _, item := range items {
		if item.SeriesID != "" {
			wanted[item.SeriesID] = true
		}
	}
	out := map[string]IDs{}
	ids := make([]string, 0, len(wanted))
	for id := range wanted {
		ids = append(ids, id)
	}
	for start := 0; start < len(ids); start += 100 {
		batch := ids[start:min(start+100, len(ids))]
		var page jfItems
		if err := j.call(ctx, http.MethodGet, "/Users/"+url.PathEscape(userID)+"/Items",
			url.Values{"Ids": {strings.Join(batch, ",")}, "Fields": {"ProviderIds"}}, nil, &page); err != nil {
			return nil, err
		}
		for _, s := range page.Items {
			out[s.ID] = providerIDs(s.ProviderIDs)
		}
	}
	return out, nil
}

func parseJFTime(value string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.0000000Z", "2006-01-02T15:04:05"} {
		if t, err := time.Parse(layout, value); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// jfIndex maps external IDs to item IDs for one user.
type jfIndex struct {
	movies   map[string]string
	series   map[string]string
	mu       sync.Mutex
	episodes map[string]map[string]string
	// files maps file keys to item IDs: movies at build time, episodes the
	// first time an episode needs a file match.
	files        map[string]string
	episodeFiles bool
}

func (j *Jellyfin) index(ctx context.Context, userID string) (*jfIndex, error) {
	j.mu.Lock()
	cached := j.indexes[userID]
	j.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	index := &jfIndex{movies: map[string]string{}, series: map[string]string{}, episodes: map[string]map[string]string{}, files: map[string]string{}}
	for kind, target := range map[string]map[string]string{"Movie": index.movies, "Series": index.series} {
		items, err := j.items(ctx, userID, url.Values{"Recursive": {"true"}, "IncludeItemTypes": {kind}, "Fields": {"ProviderIds,Path"}})
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if kind == "Movie" {
				for _, fk := range j.title(item, IDs{}).FileKeys() {
					index.files[fk] = item.ID
				}
			}
			for _, pair := range providerIDs(item.ProviderIDs).pairs() {
				if _, taken := target[pair[0]+":"+pair[1]]; !taken {
					target[pair[0]+":"+pair[1]] = item.ID
				}
			}
		}
	}
	j.mu.Lock()
	if j.indexes == nil {
		j.indexes = map[string]*jfIndex{}
	}
	j.indexes[userID] = index
	j.mu.Unlock()
	return index, nil
}

func (j *Jellyfin) Resolve(ctx context.Context, account Account, titles []Title) (map[int]string, error) {
	index, err := j.index(ctx, account.ID)
	if err != nil {
		return nil, err
	}
	found := map[int]string{}
	for i, t := range titles {
		switch t.Kind {
		case Movie:
			if ref := lookupIDs(index.movies, t.IDs); ref != "" {
				found[i] = ref
			}
		case Episode:
			if series := lookupIDs(index.series, t.Series); series != "" {
				episodes, err := j.seriesEpisodes(ctx, index, account.ID, series)
				if err != nil {
					return nil, err
				}
				if ref := episodes[strconv.Itoa(t.Season)+"x"+strconv.Itoa(t.Episode)]; ref != "" {
					found[i] = ref
				}
			}
		}
		if _, ok := found[i]; ok || len(t.Files) == 0 {
			continue
		}
		// No ID match: fall back to the file name.
		if t.Kind == Episode {
			if err := j.indexEpisodeFiles(ctx, index, account.ID); err != nil {
				return nil, err
			}
		}
		index.mu.Lock()
		for _, fk := range t.FileKeys() {
			if ref := index.files[fk]; ref != "" {
				found[i] = ref
				break
			}
		}
		index.mu.Unlock()
	}
	return found, nil
}

// indexEpisodeFiles adds every episode's file to the index, once per run.
func (j *Jellyfin) indexEpisodeFiles(ctx context.Context, index *jfIndex, userID string) error {
	index.mu.Lock()
	done := index.episodeFiles
	index.mu.Unlock()
	if done {
		return nil
	}
	items, err := j.items(ctx, userID, url.Values{"Recursive": {"true"}, "IncludeItemTypes": {"Episode"}, "Fields": {"Path"}})
	if err != nil {
		return err
	}
	index.mu.Lock()
	defer index.mu.Unlock()
	for _, item := range items {
		item.Type = "Episode"
		for _, fk := range j.title(item, IDs{}).FileKeys() {
			index.files[fk] = item.ID
		}
	}
	index.episodeFiles = true
	return nil
}

func (j *Jellyfin) seriesEpisodes(ctx context.Context, index *jfIndex, userID, series string) (map[string]string, error) {
	index.mu.Lock()
	episodes, ok := index.episodes[series]
	index.mu.Unlock()
	if ok {
		return episodes, nil
	}
	items, err := j.items(ctx, userID, url.Values{"ParentId": {series}, "Recursive": {"true"}, "IncludeItemTypes": {"Episode"}})
	if err != nil {
		return nil, err
	}
	episodes = map[string]string{}
	for _, item := range items {
		episodes[strconv.Itoa(int(item.ParentIndexNumber))+"x"+strconv.Itoa(int(item.IndexNumber))] = item.ID
	}
	index.mu.Lock()
	index.episodes[series] = episodes
	index.mu.Unlock()
	return episodes, nil
}

func (j *Jellyfin) MarkWatched(ctx context.Context, account Account, ref string, at time.Time) error {
	query := url.Values{}
	if !at.IsZero() {
		if j.name == "emby" {
			query.Set("DatePlayed", at.UTC().Format("20060102150405"))
		} else {
			query.Set("datePlayed", at.UTC().Format(time.RFC3339))
		}
	}
	return j.call(ctx, http.MethodPost, "/Users/"+url.PathEscape(account.ID)+"/PlayedItems/"+url.PathEscape(ref), query, nil, nil)
}

func (j *Jellyfin) MarkUnwatched(ctx context.Context, account Account, ref string) error {
	return j.call(ctx, http.MethodDelete, "/Users/"+url.PathEscape(account.ID)+"/PlayedItems/"+url.PathEscape(ref), nil, nil, nil)
}

// SetPosition updates the resume point. Jellyfin 10.9 moved the route, so
// the older one is tried when the newer is missing.
func (j *Jellyfin) SetPosition(ctx context.Context, account Account, ref string, position, _ time.Duration) error {
	body := map[string]any{"PlaybackPositionTicks": int64(position / nanosPerTick)}
	legacy := "/Users/" + url.PathEscape(account.ID) + "/Items/" + url.PathEscape(ref) + "/UserData"
	if j.name == "emby" {
		return j.call(ctx, http.MethodPost, legacy, nil, body, nil)
	}
	err := j.call(ctx, http.MethodPost, "/UserItems/"+url.PathEscape(ref)+"/UserData", url.Values{"userId": {account.ID}}, body, nil)
	if isStatus(err, http.StatusNotFound) || isStatus(err, http.StatusMethodNotAllowed) {
		return j.call(ctx, http.MethodPost, legacy, nil, body, nil)
	}
	return err
}

func (j *Jellyfin) BeginRun() {
	j.mu.Lock()
	j.indexes = nil
	j.mu.Unlock()
}
