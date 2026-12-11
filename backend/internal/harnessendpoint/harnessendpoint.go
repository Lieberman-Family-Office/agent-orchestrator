// Package harnessendpoint reads and writes the native harness's saved router.
package harnessendpoint

import (
	"encoding/json"
	"errors"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const native = "anthropic-native"

// ValidRouterOrigin accepts only a literal HTTP loopback IP and explicit port.
func ValidRouterOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Port() == "" || raw != "http://"+u.Host {
		return false
	}
	addr, err := netip.ParseAddr(u.Hostname())
	return err == nil && addr.IsLoopback() && addr.Zone() == ""
}

// Input holds the router settings stored in the native harness's endpoint.json.
type Input struct {
	BaseURL string `json:"baseUrl"`
	APIKey  string `json:"apiKey"`
	Model   string `json:"model,omitempty"`
}

type config struct {
	Input
	AuthStyle string    `json:"authStyle"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// Store reads and writes the native harness's router configuration.
type Store struct{ path string }

// ForDataDir returns the router store for an absolute AO data directory.
func ForDataDir(dataDir string) Store {
	if !filepath.IsAbs(dataDir) {
		return Store{}
	}
	return Store{filepath.Join(dataDir, "harness-endpoints", native, "endpoint.json")}
}

func (s Store) load() (config, error) {
	if s.path == "" {
		return config{}, nil
	}
	data, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return config{}, nil
	}
	if err != nil {
		return config{}, err
	}
	var c config
	if json.Unmarshal(data, &c) != nil || !ValidRouterOrigin(c.BaseURL) || strings.TrimSpace(c.APIKey) == "" || (c.AuthStyle != "" && c.AuthStyle != "bearer") {
		return config{}, errors.New("invalid saved native router configuration")
	}
	return c, nil
}

var saveMu sync.Mutex

// Save keeps a stored key only when the origin remains unchanged.
func (s Store) Save(harness string, in Input, now time.Time) (bool, error) {
	if harness != native || s.path == "" || !ValidRouterOrigin(in.BaseURL) || strings.ContainsAny(in.APIKey, "\r\n\x00") || strings.ContainsAny(in.Model, " \t\r\n\x00") {
		return false, errors.New("invalid native router configuration")
	}
	saveMu.Lock()
	defer saveMu.Unlock()
	if strings.TrimSpace(in.APIKey) == "" {
		c, err := s.load()
		if err != nil {
			return false, err
		}
		if c.BaseURL != in.BaseURL {
			return false, ErrIncompleteOverride
		}
		in.APIKey = c.APIKey
	}
	data, err := json.Marshal(config{Input: in, AuthStyle: "bearer", UpdatedAt: now.UTC()})
	if err != nil {
		return false, err
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false, err
	}
	f, err := os.CreateTemp(dir, ".endpoint-*.tmp")
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if _, err = f.Write(data); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if err := os.Rename(f.Name(), s.path); err != nil {
		return false, err
	}
	return true, nil
}

// ErrIncompleteOverride indicates missing or conflicting settings for a router override.
var ErrIncompleteOverride = errors.New("changing the native router origin requires its own API key")

// ProjectEnv binds a saved key to its origin. Other origins must supply their own key.
func (s Store) ProjectEnv(harness string, project map[string]string, caseInsensitive bool) (map[string]string, error) {
	if harness != native {
		return nil, nil
	}
	c, err := s.load()
	if err != nil || c.BaseURL == "" {
		return nil, err
	}
	env := map[string]string{"NINEROUTER_BASE_URL": c.BaseURL, "NINEROUTER_API_KEY": c.APIKey}
	if c.Model != "" {
		env["ANTHROPIC_MODEL"] = c.Model
	}
	overrides := make(map[string]string)
	for _, name := range []string{"NINEROUTER_BASE_URL", "NINEROUTER_API_KEY", "ANTHROPIC_MODEL"} {
		for k, v := range project {
			if k != name && (!caseInsensitive || !strings.EqualFold(k, name)) {
				continue
			}
			if prev, ok := overrides[name]; ok && prev != v {
				return nil, ErrIncompleteOverride
			}
			overrides[name] = v
		}
	}
	if origin, ok := overrides["NINEROUTER_BASE_URL"]; ok && origin != c.BaseURL {
		if !ValidRouterOrigin(origin) || strings.TrimSpace(overrides["NINEROUTER_API_KEY"]) == "" {
			return nil, ErrIncompleteOverride
		}
		delete(env, "ANTHROPIC_MODEL")
	}
	for k, v := range overrides {
		env[k] = v
	}
	return env, nil
}
