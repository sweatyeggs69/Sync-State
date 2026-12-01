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

const (
	plexProduct       = "Sync State"
	plexClientID      = "silo-sync-state"
	plexLibraryID     = "com.plexapp.plugins.library"
	defaultPlexTVBase = "https://plex.tv"
	plexPageSize      = 200
)

// Plex syncs a Plex Media Server. The owner's token finds every user who can
// use the server and each one's own server token; reads and writes for a
// person use that person's token, so they touch only their own history.
type Plex struct {
	base       string
	ownerToken string
	plexTV     string
	http       *http.Client

	mu        sync.Mutex
	machineID string
	users     map[string]*plexUser // by ID
	tokens    map[string]string    // user ID -> server token
	index     *plexIndex
}

func NewPlex(cfg RemoteConfig, client *http.Client) (*Plex, error) {
	base, err := baseURL("Plex", cfg.URL)
	if err != nil {
		return nil, err
	}
	if cfg.Key == "" {
		return nil, errors.New("enter the Plex owner token")
	}
	return &Plex{base: base, ownerToken: cfg.Key, plexTV: defaultPlexTVBase, http: defaultClient(client)}, nil
}

func (p *Plex) Name() string { return "plex" }

// --- Plex response models ---------------------------------------------------

type plexContainer struct {
	MediaContainer struct {
		TotalSize         *int           `json:"totalSize"`
		MachineIdentifier string         `json:"machineIdentifier"`
		Directory         []plexSection  `json:"Directory"`
		Metadata          []plexMetadata `json:"Metadata"`
	} `json:"MediaContainer"`
}

type plexSection struct {
	Key  string `json:"key"`
	Type string `json:"type"`
}

type plexMetadata struct {
	RatingKey string `json:"ratingKey"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	GUID      string `json:"guid"`
	GUIDs     []struct {
		ID string `json:"id"`
	} `json:"Guid"`
	ViewCount            flexInt `json:"viewCount"`
	LastViewedAt         flexInt `json:"lastViewedAt"`
	ViewOffset           flexInt `json:"viewOffset"`
	Duration             flexInt `json:"duration"`
	UpdatedAt            flexInt `json:"updatedAt"`
	Index                flexInt `json:"index"`
	ParentIndex          flexInt `json:"parentIndex"`
	GrandparentRatingKey string  `json:"grandparentRatingKey"`
	GrandparentTitle     string  `json:"grandparentTitle"`
	Media                []struct {
		Part []struct {
			File string `json:"file"`
		} `json:"Part"`
	} `json:"Media"`
}

// withFiles adds the item's file paths to a title.
func (item plexMetadata) withFiles(t Title) Title {
	for _, m := range item.Media {
		for _, part := range m.Part {
			t.addFile(part.File)
		}
	}
	return t
}

// plexIDs turns Plex GUIDs such as "imdb://tt0111161" into IDs. Legacy agent
// GUIDs ("com.plexapp.agents.thetvdb://73244/1/1?lang=en") are understood.
func plexIDs(item plexMetadata) IDs {
	var ids IDs
	add := func(raw string) {
		scheme, value, ok := strings.Cut(raw, "://")
		if !ok {
			return
		}
		value, _, _ = strings.Cut(value, "?")
		value, _, _ = strings.Cut(value, "/")
		ids.set(strings.TrimPrefix(scheme, "com.plexapp.agents."), value)
	}
	for _, g := range item.GUIDs {
		add(g.ID)
	}
	if !strings.HasPrefix(item.GUID, "plex://") {
		add(item.GUID)
	}
	return ids
}

func plexTime(seconds flexInt) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Unix(int64(seconds), 0).UTC()
}

// --- server calls -----------------------------------------------------------

func (p *Plex) get(ctx context.Context, token, path string, query url.Values, out any) error {
	u := p.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return doRequest(ctx, p.http, request{server: "Plex", method: http.MethodGet, url: u, headers: map[string]string{
		"X-Plex-Token": token, "X-Plex-Product": plexProduct, "X-Plex-Client-Identifier": plexClientID,
	}}, out)
}

func (p *Plex) tv(ctx context.Context, token, method, path string, body url.Values, xml bool, out any) error {
	return doRequest(ctx, p.http, request{server: "plex.tv", method: method, url: strings.TrimRight(p.plexTV, "/") + path, xml: xml, body: body, headers: map[string]string{
		"X-Plex-Token": token, "X-Plex-Product": plexProduct, "X-Plex-Client-Identifier": plexClientID,
	}}, out)
}

func (p *Plex) machine(ctx context.Context) (string, error) {
	p.mu.Lock()
	id := p.machineID
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	var out plexContainer
	if err := p.get(ctx, "", "/identity", nil, &out); err != nil || out.MediaContainer.MachineIdentifier == "" {
		return "", errors.New("could not reach a Plex Media Server at " + p.base)
	}
	p.mu.Lock()
	p.machineID = out.MediaContainer.MachineIdentifier
	p.mu.Unlock()
	return out.MediaContainer.MachineIdentifier, nil
}

func (p *Plex) sections(ctx context.Context, token string) ([]plexSection, error) {
	var out plexContainer
	if err := p.get(ctx, token, "/library/sections", nil, &out); err != nil {
		return nil, err
	}
	var sections []plexSection
	for _, s := range out.MediaContainer.Directory {
		if s.Type == "movie" || s.Type == "show" {
			sections = append(sections, s)
		}
	}
	return sections, nil
}

// listAll reads every item of one Plex type in a section, page by page.
func (p *Plex) listAll(ctx context.Context, token, section string, plexType int) ([]plexMetadata, error) {
	var all []plexMetadata
	for offset := 0; ; {
		var out plexContainer
		err := p.get(ctx, token, "/library/sections/"+url.PathEscape(section)+"/all", url.Values{
			"type": {strconv.Itoa(plexType)}, "includeGuids": {"1"},
			"X-Plex-Container-Start": {strconv.Itoa(offset)}, "X-Plex-Container-Size": {strconv.Itoa(plexPageSize)},
		}, &out)
		if err != nil {
			return nil, err
		}
		page := out.MediaContainer.Metadata
		all = append(all, page...)
		offset += len(page)
		total := offset
		if out.MediaContainer.TotalSize != nil {
			total = *out.MediaContainer.TotalSize
		}
		if len(page) == 0 || offset >= total {
			return all, nil
		}
	}
}

// --- people -----------------------------------------------------------------

type plexUser struct {
	ID, Username, Title, Email string
	Home, Protected            bool
	token                      string
}

func (p *Plex) Accounts(ctx context.Context) ([]Account, error) {
	users, err := p.loadUsers(ctx)
	if err != nil {
		return nil, err
	}
	var accounts []Account
	for _, u := range users {
		accounts = append(accounts, Account{ID: u.ID, Name: firstNonEmpty(u.Username, u.Title), Aliases: []string{u.Title, u.Email}})
	}
	sort.Slice(accounts, func(i, j int) bool { return strings.ToLower(accounts[i].Name) < strings.ToLower(accounts[j].Name) })
	return accounts, nil
}

func (p *Plex) loadUsers(ctx context.Context) (map[string]*plexUser, error) {
	p.mu.Lock()
	cached := p.users
	p.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	machineID, err := p.machine(ctx)
	if err != nil {
		return nil, err
	}
	var owner struct {
		ID       int64  `json:"id"`
		Username string `json:"username"`
		Title    string `json:"title"`
		Email    string `json:"email"`
	}
	if err := p.tv(ctx, p.ownerToken, http.MethodGet, "/api/v2/user", nil, false, &owner); err != nil {
		return nil, err
	}
	users := map[string]*plexUser{}
	ownerID := strconv.FormatInt(owner.ID, 10)
	users[ownerID] = &plexUser{ID: ownerID, Username: owner.Username, Title: owner.Title, Email: owner.Email, Home: true, token: p.ownerToken}

	var shared struct {
		Servers []struct {
			UserID      string `xml:"userID,attr"`
			Username    string `xml:"username,attr"`
			Email       string `xml:"email,attr"`
			AccessToken string `xml:"accessToken,attr"`
		} `xml:"SharedServer"`
	}
	if err := p.tv(ctx, p.ownerToken, http.MethodGet, "/api/servers/"+url.PathEscape(machineID)+"/shared_servers", nil, true, &shared); err != nil {
		if isStatus(err, http.StatusUnauthorized) || isStatus(err, http.StatusForbidden) {
			return nil, errors.New("the Plex token must belong to the account that owns the server")
		}
		return nil, err
	}
	for _, s := range shared.Servers {
		if s.UserID != "" && s.UserID != ownerID {
			users[s.UserID] = &plexUser{ID: s.UserID, Username: firstNonEmpty(s.Username, s.Email), Email: s.Email, token: s.AccessToken}
		}
	}
	var home struct {
		Users []struct {
			ID        string `xml:"id,attr"`
			Title     string `xml:"title,attr"`
			Username  string `xml:"username,attr"`
			Protected string `xml:"protected,attr"`
		} `xml:"User"`
	}
	if err := p.tv(ctx, p.ownerToken, http.MethodGet, "/api/home/users", nil, true, &home); err == nil {
		for _, h := range home.Users {
			if h.ID == "" {
				continue
			}
			u := users[h.ID]
			if u == nil {
				u = &plexUser{ID: h.ID}
				users[h.ID] = u
			}
			u.Home = true
			u.Protected = u.Protected || h.Protected == "1"
			u.Title = firstNonEmpty(h.Title, u.Title)
			u.Username = firstNonEmpty(u.Username, h.Username, h.Title)
		}
	}
	p.mu.Lock()
	p.users = users
	p.mu.Unlock()
	return users, nil
}

// token returns a token that acts as the account on the server.
func (p *Plex) token(ctx context.Context, account Account) (string, error) {
	users, err := p.loadUsers(ctx)
	if err != nil {
		return "", err
	}
	user := users[account.ID]
	if user == nil {
		return "", errors.New("Plex user " + account.Name + " no longer uses this server")
	}
	if user.token != "" {
		return user.token, nil
	}
	p.mu.Lock()
	cached := p.tokens[account.ID]
	p.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	if !user.Home || user.Protected {
		return "", errors.New("Plex user " + account.Name + " is protected by a Plex Home PIN; share the server with them instead")
	}
	var switched struct {
		AuthToken string `xml:"authenticationToken,attr"`
	}
	if err := p.tv(ctx, p.ownerToken, http.MethodPost, "/api/home/users/"+url.PathEscape(user.ID)+"/switch", url.Values{}, true, &switched); err != nil || switched.AuthToken == "" {
		return "", errors.New("could not switch to Plex Home user " + account.Name)
	}
	machineID, err := p.machine(ctx)
	if err != nil {
		return "", err
	}
	var resources []struct {
		ClientIdentifier string `json:"clientIdentifier"`
		AccessToken      string `json:"accessToken"`
	}
	if err := p.tv(ctx, switched.AuthToken, http.MethodGet, "/api/v2/resources?includeHttps=1", nil, false, &resources); err != nil {
		return "", err
	}
	for _, r := range resources {
		if r.ClientIdentifier == machineID && r.AccessToken != "" {
			p.mu.Lock()
			if p.tokens == nil {
				p.tokens = map[string]string{}
			}
			p.tokens[account.ID] = r.AccessToken
			p.mu.Unlock()
			return r.AccessToken, nil
		}
	}
	return "", errors.New("Plex Home user " + account.Name + " has no access to this server")
}

// --- state --------------------------------------------------------------------

// Read lists the account's watched and partly watched movies and episodes.
func (p *Plex) Read(ctx context.Context, account Account) ([]Record, error) {
	token, err := p.token(ctx, account)
	if err != nil {
		return nil, err
	}
	index, err := p.libraryIndex(ctx)
	if err != nil {
		return nil, err
	}
	sections, err := p.sections(ctx, token)
	if err != nil {
		return nil, err
	}
	var records []Record
	for _, section := range sections {
		plexType := 1
		if section.Type == "show" {
			plexType = 4
		}
		items, err := p.listAll(ctx, token, section.Key, plexType)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.ViewCount <= 0 && item.ViewOffset <= 0 {
				continue
			}
			title := Title{Kind: Movie, IDs: plexIDs(item), Name: item.Title}
			if item.Type == "episode" {
				title = Title{Kind: Episode, IDs: plexIDs(item), Series: index.showIDs[item.GrandparentRatingKey],
					Season: int(item.ParentIndex), Episode: int(item.Index), Name: item.GrandparentTitle + " " + seLabel(int(item.ParentIndex), int(item.Index))}
			}
			title = item.withFiles(title)
			if !title.matchable() {
				continue
			}
			rec := Record{Title: title, Ref: item.RatingKey, Duration: time.Duration(item.Duration) * time.Millisecond}
			if item.ViewCount > 0 {
				rec.Watched, rec.WatchedAt = true, plexTime(item.LastViewedAt)
			}
			if item.ViewOffset > 0 {
				rec.Position = time.Duration(item.ViewOffset) * time.Millisecond
				rec.PositionAt = plexTime(max(item.LastViewedAt, item.UpdatedAt))
			}
			records = append(records, rec)
		}
	}
	return records, nil
}

func seLabel(season, episode int) string {
	return "S" + pad2(season) + "E" + pad2(episode)
}

func pad2(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}

// plexIndex maps external IDs to rating keys. Library contents are the same
// for every user, so it is built once per run with the owner's token.
type plexIndex struct {
	movies   map[string]string
	shows    map[string]string
	showIDs  map[string]IDs
	mu       sync.Mutex
	episodes map[string]map[string]string // show -> "SxE" -> ratingKey
	// files maps file keys to rating keys: movies at build time, episodes
	// the first time an episode needs a file match.
	files        map[string]string
	episodeFiles bool
	sections     []plexSection
}

func (p *Plex) libraryIndex(ctx context.Context) (*plexIndex, error) {
	p.mu.Lock()
	cached := p.index
	p.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	sections, err := p.sections(ctx, p.ownerToken)
	if err != nil {
		return nil, err
	}
	index := &plexIndex{movies: map[string]string{}, shows: map[string]string{}, showIDs: map[string]IDs{},
		episodes: map[string]map[string]string{}, files: map[string]string{}, sections: sections}
	for _, section := range sections {
		plexType, target := 1, index.movies
		if section.Type == "show" {
			plexType, target = 2, index.shows
		}
		items, err := p.listAll(ctx, p.ownerToken, section.Key, plexType)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			ids := plexIDs(item)
			if plexType == 2 {
				index.showIDs[item.RatingKey] = ids
			} else {
				for _, fk := range item.withFiles(Title{Kind: Movie}).FileKeys() {
					index.files[fk] = item.RatingKey
				}
			}
			for _, pair := range ids.pairs() {
				if _, taken := target[pair[0]+":"+pair[1]]; !taken {
					target[pair[0]+":"+pair[1]] = item.RatingKey
				}
			}
		}
	}
	p.mu.Lock()
	p.index = index
	p.mu.Unlock()
	return index, nil
}

func lookupIDs(target map[string]string, ids IDs) string {
	for _, pair := range ids.pairs() {
		if ref := target[pair[0]+":"+pair[1]]; ref != "" {
			return ref
		}
	}
	return ""
}

func (p *Plex) Resolve(ctx context.Context, _ Account, titles []Title) (map[int]string, error) {
	index, err := p.libraryIndex(ctx)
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
			if show := lookupIDs(index.shows, t.Series); show != "" {
				episodes, err := p.showEpisodes(ctx, index, show)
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
			if err := p.indexEpisodeFiles(ctx, index); err != nil {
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

// indexEpisodeFiles adds every episode's files to the index, once per run.
func (p *Plex) indexEpisodeFiles(ctx context.Context, index *plexIndex) error {
	index.mu.Lock()
	done := index.episodeFiles
	index.mu.Unlock()
	if done {
		return nil
	}
	files := map[string]string{}
	for _, section := range index.sections {
		if section.Type != "show" {
			continue
		}
		items, err := p.listAll(ctx, p.ownerToken, section.Key, 4)
		if err != nil {
			return err
		}
		for _, item := range items {
			for _, fk := range item.withFiles(Title{Kind: Episode}).FileKeys() {
				files[fk] = item.RatingKey
			}
		}
	}
	index.mu.Lock()
	for k, v := range files {
		index.files[k] = v
	}
	index.episodeFiles = true
	index.mu.Unlock()
	return nil
}

func (p *Plex) showEpisodes(ctx context.Context, index *plexIndex, show string) (map[string]string, error) {
	index.mu.Lock()
	episodes, ok := index.episodes[show]
	index.mu.Unlock()
	if ok {
		return episodes, nil
	}
	var out plexContainer
	if err := p.get(ctx, p.ownerToken, "/library/metadata/"+url.PathEscape(show)+"/allLeaves", nil, &out); err != nil {
		return nil, err
	}
	episodes = map[string]string{}
	for _, item := range out.MediaContainer.Metadata {
		episodes[strconv.Itoa(int(item.ParentIndex))+"x"+strconv.Itoa(int(item.Index))] = item.RatingKey
	}
	index.mu.Lock()
	index.episodes[show] = episodes
	index.mu.Unlock()
	return episodes, nil
}

// --- writes -------------------------------------------------------------------

func (p *Plex) action(ctx context.Context, account Account, path string, query url.Values) error {
	token, err := p.token(ctx, account)
	if err != nil {
		return err
	}
	query.Set("identifier", plexLibraryID)
	return p.get(ctx, token, path, query, nil)
}

// MarkWatched adds a play. Plex stamps it with the time it arrives.
func (p *Plex) MarkWatched(ctx context.Context, account Account, ref string, _ time.Time) error {
	return p.action(ctx, account, "/:/scrobble", url.Values{"key": {ref}})
}

func (p *Plex) MarkUnwatched(ctx context.Context, account Account, ref string) error {
	return p.action(ctx, account, "/:/unscrobble", url.Values{"key": {ref}})
}

func (p *Plex) SetPosition(ctx context.Context, account Account, ref string, position, _ time.Duration) error {
	return p.action(ctx, account, "/:/progress", url.Values{
		"key": {ref}, "time": {strconv.FormatInt(position.Milliseconds(), 10)}, "state": {"stopped"},
	})
}

// BeginRun drops per-run caches so a run sees new users and titles.
func (p *Plex) BeginRun() {
	p.mu.Lock()
	p.users, p.tokens, p.index = nil, nil, nil
	p.mu.Unlock()
}
