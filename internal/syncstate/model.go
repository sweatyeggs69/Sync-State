// Package syncstate keeps watched, unwatched and resume state in step for
// each mapped person across Silo, Plex, Jellyfin and Emby.
package syncstate

import (
	"context"
	"strconv"
	"strings"
	"time"
)

// Kind is what a title is. Only movies and episodes carry watch state.
type Kind int

const (
	Movie Kind = iota + 1
	Episode
)

// IDs are a title's external identifiers.
type IDs struct {
	IMDB string `json:"imdb,omitempty"`
	TMDB string `json:"tmdb,omitempty"`
	TVDB string `json:"tvdb,omitempty"`
}

func (ids IDs) empty() bool { return ids.IMDB == "" && ids.TMDB == "" && ids.TVDB == "" }

// set records an ID under its namespace, accepting the spellings servers use.
func (ids *IDs) set(namespace, value string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return
	}
	switch strings.ToLower(strings.TrimSpace(namespace)) {
	case "imdb":
		if ids.IMDB == "" {
			ids.IMDB = value
		}
	case "tmdb", "themoviedb":
		if ids.TMDB == "" {
			ids.TMDB = value
		}
	case "tvdb", "thetvdb":
		if ids.TVDB == "" {
			ids.TVDB = value
		}
	}
}

// pairs lists the IDs in matching order: IMDb never collides across kinds,
// TVDB series and episode IDs can.
func (ids IDs) pairs() [][2]string {
	var out [][2]string
	for _, p := range [][2]string{{"imdb", ids.IMDB}, {"tmdb", ids.TMDB}, {"tvdb", ids.TVDB}} {
		if p[1] != "" {
			out = append(out, p)
		}
	}
	return out
}

// Title identifies a movie or an episode independently of any server.
type Title struct {
	Kind    Kind   `json:"k"`
	IDs     IDs    `json:"ids,omitzero"`
	Series  IDs    `json:"series,omitzero"`
	Season  int    `json:"s,omitempty"`
	Episode int    `json:"e,omitempty"`
	Name    string `json:"n,omitempty"`
	// Files are the title's files as fileTail keys, for matching by file
	// name when external IDs don't settle it.
	Files []string `json:"f,omitempty"`
}

// addFile records a file path as a match key.
func (t *Title) addFile(path string) {
	if tail := fileTail(path, t.Kind); tail != "" {
		for _, f := range t.Files {
			if f == tail {
				return
			}
		}
		t.Files = append(t.Files, tail)
	}
}

// fileTail reduces a path to what is the same on every server that sees
// the same file through its own mount: the last folders and the file name,
// lowercased, without the extension. Movies keep one folder, episodes two
// (show and season), so generic file names don't collide across titles.
func fileTail(path string, kind Kind) string {
	parts := strings.FieldsFunc(strings.ReplaceAll(path, "\\", "/"), func(r rune) bool { return r == '/' })
	if len(parts) == 0 {
		return ""
	}
	keep := 2
	if kind == Episode {
		keep = 3
	}
	if len(parts) > keep {
		parts = parts[len(parts)-keep:]
	}
	last := parts[len(parts)-1]
	if dot := strings.LastIndex(last, "."); dot > 0 && len(last)-dot <= 5 {
		last = last[:dot]
	}
	parts[len(parts)-1] = last
	for i, p := range parts {
		parts[i] = strings.Join(strings.Fields(strings.ToLower(p)), " ")
	}
	if len(last) < 3 {
		return ""
	}
	return strings.Join(parts, "/")
}

// FileKeys are the title's file match keys.
func (t Title) FileKeys() []string {
	keys := make([]string, 0, len(t.Files))
	for _, f := range t.Files {
		keys = append(keys, "f:"+f)
	}
	return keys
}

// allKeys are the ID keys followed by the file keys.
func (t Title) allKeys() []string { return append(t.Keys(), t.FileKeys()...) }

// matchable reports whether the title can be matched at all.
func (t Title) matchable() bool { return len(t.Keys()) > 0 || len(t.Files) > 0 }

// identity is what a title says about which movie or show it is, used to
// refuse a file match between titles that disagree.
func (t Title) identity() map[string]string {
	ids := t.IDs
	if t.Kind == Episode {
		ids = t.Series
	}
	out := map[string]string{"kind": strconv.Itoa(int(t.Kind))}
	for _, p := range ids.pairs() {
		out[p[0]] = p[1]
	}
	return out
}

// Keys are the match keys a title is known by. Two titles on different
// servers are the same title when they share any key.
func (t Title) Keys() []string {
	var keys []string
	switch t.Kind {
	case Movie:
		for _, p := range t.IDs.pairs() {
			keys = append(keys, "m:"+p[0]+":"+p[1])
		}
	case Episode:
		if t.Season >= 0 && t.Episode > 0 {
			se := ":" + strconv.Itoa(t.Season) + "x" + strconv.Itoa(t.Episode)
			for _, p := range t.Series.pairs() {
				keys = append(keys, "e:"+p[0]+":"+p[1]+se)
			}
		}
		// An episode's own IMDb ID is unique; other episode IDs are not used,
		// because some servers hand out series IDs in their place.
		if t.IDs.IMDB != "" {
			keys = append(keys, "ei:"+t.IDs.IMDB)
		}
	}
	return keys
}

func (t Title) label() string {
	if t.Name != "" {
		return t.Name
	}
	if keys := t.allKeys(); len(keys) > 0 {
		return keys[0]
	}
	return "untitled"
}

// Record is one title's state for one person on one server.
type Record struct {
	Title Title `json:"t"`
	// Ref is the server's own ID for the title (Plex ratingKey, Jellyfin
	// item ID, Silo content ID).
	Ref       string    `json:"r"`
	Watched   bool      `json:"w,omitempty"`
	WatchedAt time.Time `json:"wa,omitzero"`
	// Position and Duration describe an unfinished play; Position is zero
	// when there is none.
	Position   time.Duration `json:"p,omitempty"`
	Duration   time.Duration `json:"d,omitempty"`
	PositionAt time.Time     `json:"pa,omitzero"`
}

// Account is a person on a server: a Plex, Jellyfin or Emby user, or a Silo
// profile.
type Account struct {
	ID   string
	Name string
	// Aliases are other names the account can be written as in the People
	// setting, such as an email address.
	Aliases []string
}

// Endpoint is one server the engine syncs. Methods take the account they
// act for; an endpoint caches what it needs between calls of one run.
type Endpoint interface {
	// Name is the endpoint's kind as written in the People setting:
	// "silo", "plex", "jellyfin" or "emby".
	Name() string
	Accounts(ctx context.Context) ([]Account, error)
	// Read returns every title the account has watched or partly watched.
	Read(ctx context.Context, account Account) ([]Record, error)
	// Resolve finds the server's Ref for titles the account has no state
	// on. Missing titles are left out of the result.
	Resolve(ctx context.Context, account Account, titles []Title) (map[int]string, error)
	MarkWatched(ctx context.Context, account Account, ref string, at time.Time) error
	MarkUnwatched(ctx context.Context, account Account, ref string) error
	SetPosition(ctx context.Context, account Account, ref string, position, duration time.Duration) error
}
