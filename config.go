package sablier_traefik_plugin

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/sablierapp/sablier/client"
)

// StringOrStringSlice is a []string config field that can be deserialized from
// either a single JSON string or a JSON/YAML array of strings. Traefik's
// configuration system also coerces a single string into a one-element slice
// when loading YAML or Docker-label configs (weak-decode behaviour), so both
// forms below are accepted:
//
//	ignoreUserAgent: curl                # single value (backward-compatible)
//	ignoreUserAgent:                     # list
//	  - curl
//	  - "(?i)uptimerobot"
type StringOrStringSlice []string

// UnmarshalJSON implements json.Unmarshaler so that this field accepts both a
// JSON string ("curl") and a JSON array (["curl","(?i)uptimerobot"]).
func (s *StringOrStringSlice) UnmarshalJSON(data []byte) error {
	// Try JSON array first.
	var arr []string
	if err := json.Unmarshal(data, &arr); err == nil {
		*s = arr
		return nil
	}
	// Fall back to a single JSON string.
	var single string
	if err := json.Unmarshal(data, &single); err != nil {
		return fmt.Errorf("ignoreUserAgent: expected a string or an array of strings")
	}
	*s = StringOrStringSlice{single}
	return nil
}

type DynamicConfiguration struct {
	DisplayName      string `yaml:"displayname"`
	ShowDetails      *bool  `yaml:"showDetails"`
	Theme            string `yaml:"theme"`
	RefreshFrequency string `yaml:"refreshFrequency"`
}

type BlockingConfiguration struct {
	Timeout string `yaml:"timeout"`
}

type Config struct {
	SablierURL string `yaml:"sablierUrl"`
	// Deprecated: use Group instead
	Names           string `yaml:"names"`
	Group           string `yaml:"group"`
	SessionDuration string `yaml:"sessionDuration"`
	// KeepAliveInterval is how often the session is renewed, with Sablier's
	// poke endpoint, while long-lived connections (SSE, WebSocket,
	// long-polling) are open (see keepAlive). With the Docker provider,
	// Sablier's activity tracking is recommended instead: it renews the
	// session from the container's own traffic
	// (https://sablierapp.dev/features/activity/).
	KeepAliveInterval string `yaml:"keepAliveInterval"`
	FailOpen          bool   `yaml:"failOpen"`
	DialTimeout       string `yaml:"dialTimeout"`
	splittedNames     []string
	Dynamic           *DynamicConfiguration  `yaml:"dynamic"`
	Blocking          *BlockingConfiguration `yaml:"blocking"`
	IgnoreUserAgent   StringOrStringSlice    `yaml:"ignoreUserAgent" json:"ignoreUserAgent"`
	// Events turns on the events endpoint: the middleware answers the paths
	// that end with /.sablier/events with a stream of the session's state
	// (see serveEvents).
	Events bool `yaml:"events"`
}

func CreateConfig() *Config {
	return &Config{
		SablierURL:        "http://sablier:10000",
		Names:             "",
		Group:             "",
		SessionDuration:   "",
		KeepAliveInterval: "",
		FailOpen:          false,
		DialTimeout:       "",
		splittedNames:     []string{},
		Dynamic:           nil,
		Blocking:          nil,
		IgnoreUserAgent:   StringOrStringSlice{},
	}
}

// prepare validates the settings shared by both strategies and splits Names.
func (c *Config) prepare() error {
	if len(c.SablierURL) == 0 {
		return fmt.Errorf("sablierURL cannot be empty")
	}

	names := strings.Split(c.Names, ",")
	for i := range names {
		names[i] = strings.TrimSpace(names[i])
	}

	if len(names) >= 1 && len(names[0]) > 0 {
		c.splittedNames = names
	}

	if len(c.splittedNames) == 0 && len(c.Group) == 0 {
		return fmt.Errorf("you must specify at least one name or a group")
	}

	// Sablier refuses a request with both (since v1.8.3), so every request of
	// the middleware would fail.
	if len(c.splittedNames) > 0 && len(c.Group) > 0 {
		return fmt.Errorf("names and group cannot be combined: set only one of them")
	}

	return nil
}

// BuildParams builds the parameters of the Sablier call of each configured
// strategy.
//
// Configuring both dynamic and blocking, or neither, turns the auto mode on:
// the middleware then picks one of the two for each incoming request (see
// pickStrategy), so both are returned. With a single strategy, the other
// parameters are nil.
func (c *Config) BuildParams(middlewareName string) (dynamic *client.StartDynamicParams, blocking *client.StartBlockingParams, err error) {
	if err := c.prepare(); err != nil {
		return nil, nil, err
	}

	if c.Dynamic == nil && c.Blocking == nil {
		// Traefik only creates the dynamic or blocking block when one of its
		// options is set. A middleware that sets neither gets the auto mode
		// with the defaults of both strategies, so that a group (or names) is
		// all it needs (issue #11).
		c.Dynamic = &DynamicConfiguration{}
		c.Blocking = &BlockingConfiguration{}
	}

	if c.Dynamic != nil {
		dynamic, err = c.dynamicParams(middlewareName)
		if err != nil {
			return nil, nil, err
		}
	}

	if c.Blocking != nil {
		blocking, err = c.blockingParams()
		if err != nil {
			return nil, nil, err
		}
	}

	return dynamic, blocking, nil
}

func (c *Config) dynamicParams(middlewareName string) (*client.StartDynamicParams, error) {
	params := &client.StartDynamicParams{
		Names: c.names(),
		Group: optional(c.Group),
		Theme: optional(c.Dynamic.Theme),
	}

	if c.SessionDuration != "" {
		if _, err := time.ParseDuration(c.SessionDuration); err != nil {
			return nil, fmt.Errorf("error parsing dynamic.sessionDuration: %v", err)
		}
		params.SessionDuration = optional(c.SessionDuration)
	}

	// The display name defaults to the middleware name.
	displayName := c.Dynamic.DisplayName
	if displayName == "" {
		displayName = middlewareName
	}
	params.DisplayName = &displayName

	if c.Dynamic.RefreshFrequency != "" {
		if _, err := time.ParseDuration(c.Dynamic.RefreshFrequency); err != nil {
			return nil, fmt.Errorf("error parsing dynamic.refreshFrequency: %v", err)
		}
		params.RefreshFrequency = optional(c.Dynamic.RefreshFrequency)
	}

	if c.Dynamic.ShowDetails != nil {
		showDetails := *c.Dynamic.ShowDetails
		params.ShowDetails = &showDetails
	}

	return params, nil
}

func (c *Config) blockingParams() (*client.StartBlockingParams, error) {
	params := &client.StartBlockingParams{
		Names: c.names(),
		Group: optional(c.Group),
	}

	if c.SessionDuration != "" {
		if _, err := time.ParseDuration(c.SessionDuration); err != nil {
			return nil, fmt.Errorf("error parsing blocking.sessionDuration: %v", err)
		}
		params.SessionDuration = optional(c.SessionDuration)
	}

	if c.Blocking.Timeout != "" {
		if _, err := time.ParseDuration(c.Blocking.Timeout); err != nil {
			return nil, fmt.Errorf("error parsing blocking.timeout: %v", err)
		}
		params.Timeout = optional(c.Blocking.Timeout)
	}

	return params, nil
}

// sessionCacheWindow returns how long requests skip Sablier once the session
// is known to be ready (see sessionCache): a fraction of sessionDuration, so
// that the session is renewed long before it expires. It is 0, no cache,
// when sessionDuration is not set: the plugin does not know the duration
// Sablier then applies. Call it after BuildParams, which validates
// sessionDuration.
func (c *Config) sessionCacheWindow() time.Duration {
	if c.SessionDuration == "" {
		return 0
	}
	d, err := time.ParseDuration(c.SessionDuration)
	if err != nil || d <= 0 {
		return 0
	}
	return d / sessionCacheFraction
}

// keepAliveInterval returns the keepAliveInterval option, 0 when it is not set.
func (c *Config) keepAliveInterval() (time.Duration, error) {
	return positiveDuration("keepAliveInterval", c.KeepAliveInterval)
}

// dialTimeout returns the dialTimeout option, 0 when it is not set.
func (c *Config) dialTimeout() (time.Duration, error) {
	return positiveDuration("dialTimeout", c.DialTimeout)
}

// positiveDuration parses the value of an optional duration option that must
// be positive. It returns 0 when value is empty.
func positiveDuration(option, value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("error parsing %s: %v", option, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", option)
	}
	return d, nil
}

// pokeParams builds the parameters of the poke call that renews the session
// of a long-lived connection (see keepAlive). It renews the same session as the
// strategies, without waiting or rendering a page. Call it after BuildParams,
// which validates the configuration.
func (c *Config) pokeParams() *client.StartPokeParams {
	return &client.StartPokeParams{
		Names:           c.names(),
		Group:           optional(c.Group),
		SessionDuration: optional(c.SessionDuration),
	}
}

// names returns the configured names, or nil when there are none.
func (c *Config) names() *[]string {
	if len(c.splittedNames) == 0 {
		return nil
	}
	names := append([]string(nil), c.splittedNames...)
	return &names
}

// optional returns a pointer to a copy of value, or nil when value is empty:
// Sablier applies its defaults only to parameters that are not sent.
func optional(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}
