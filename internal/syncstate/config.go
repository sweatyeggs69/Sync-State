package syncstate

import (
	"fmt"
	"strings"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// First-sync policies.
const (
	FirstSyncMerge = "merge"
)

// RemoteConfig is one remote server's settings.
type RemoteConfig struct {
	Enabled bool
	URL     string
	Key     string
}

// Config is the plugin's settings page, parsed.
type Config struct {
	SiloKey   string
	Plex      RemoteConfig
	Jellyfin  RemoteConfig
	Emby      RemoteConfig
	People    []Person
	FirstSync string // FirstSyncMerge or an endpoint name
	Positions bool
}

// Person is one line of the People setting: a Silo profile and the
// account it pairs with on each remote server.
type Person struct {
	Line    int
	Silo    string            // "kyle" or "kyle › Kids"
	Remotes map[string]string // endpoint name -> account name
}

var remoteNames = []string{"plex", "jellyfin", "emby"}

// ParseConfig reads Runtime.Configure / TestConfiguration entries. All
// settings live in one form ("settings") so the History Import switch can
// hide the rest until it's on.
func ParseConfig(entries []*pluginv1.ConfigEntry) (Config, error) {
	values := map[string]any{}
	for _, entry := range entries {
		if entry.GetKey() == "settings" {
			values = entry.GetValue().AsMap()
		}
	}
	str := func(key string) string {
		if v, ok := values[key].(string); ok {
			return strings.TrimSpace(v)
		}
		return ""
	}
	boolean := func(key string, fallback bool) bool {
		if v, ok := values[key].(bool); ok {
			return v
		}
		return fallback
	}
	remote := func(name string) RemoteConfig {
		return RemoteConfig{Enabled: boolean(name+"_enabled", false), URL: str(name + "_url"), Key: str(name + "_api_key")}
	}
	cfg := Config{
		SiloKey:   str("silo_api_key"),
		Plex:      remote("plex"),
		Jellyfin:  remote("jellyfin"),
		Emby:      remote("emby"),
		FirstSync: str("first_sync"),
		Positions: boolean("sync_positions", true),
	}
	if cfg.FirstSync == "" {
		cfg.FirstSync = FirstSyncMerge
	}
	people, err := ParsePeople(str("people"))
	cfg.People = people
	return cfg, err
}

// Remote returns the settings for a remote endpoint name.
func (c Config) Remote(name string) RemoteConfig {
	switch name {
	case "plex":
		return c.Plex
	case "jellyfin":
		return c.Jellyfin
	case "emby":
		return c.Emby
	}
	return RemoteConfig{}
}

// ParsePeople reads lines such as
//
//	kyle › Kids = plex:Kids, jellyfin:kids
//
// Blank lines and lines starting with # are ignored.
func ParsePeople(text string) ([]Person, error) {
	var people []Person
	var problems []string
	seen := map[string]int{}
	for i, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		n := i + 1
		silo, rest, ok := strings.Cut(line, "=")
		silo = normalizeProfileName(silo)
		if !ok || silo == "" {
			problems = append(problems, fmt.Sprintf("line %d: write it as  silo-user = plex:name, jellyfin:name", n))
			continue
		}
		if prev, dup := seen[strings.ToLower(silo)]; dup {
			problems = append(problems, fmt.Sprintf("line %d: %q is already on line %d", n, silo, prev))
			continue
		}
		seen[strings.ToLower(silo)] = n
		person := Person{Line: n, Silo: silo, Remotes: map[string]string{}}
		for _, part := range strings.Split(rest, ",") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			server, name, ok := strings.Cut(part, ":")
			server = strings.ToLower(strings.TrimSpace(server))
			name = strings.TrimSpace(name)
			if !ok || name == "" || !isRemote(server) {
				problems = append(problems, fmt.Sprintf("line %d: %q should look like plex:name, jellyfin:name or emby:name", n, part))
				continue
			}
			person.Remotes[server] = name
		}
		if len(person.Remotes) == 0 {
			problems = append(problems, fmt.Sprintf("line %d: %s has no server accounts", n, silo))
			continue
		}
		people = append(people, person)
	}
	if len(problems) > 0 {
		return people, fmt.Errorf("People: %s", strings.Join(problems, "; "))
	}
	return people, nil
}

func isRemote(name string) bool {
	for _, r := range remoteNames {
		if r == name {
			return true
		}
	}
	return false
}

// normalizeProfileName accepts "kyle › Kids", "kyle > Kids" and "kyle/Kids".
func normalizeProfileName(value string) string {
	value = strings.TrimSpace(value)
	for _, sep := range []string{"›", ">", "/"} {
		if user, profile, ok := strings.Cut(value, sep); ok {
			return strings.TrimSpace(user) + " › " + strings.TrimSpace(profile)
		}
	}
	return value
}
