package sablier_traefik_plugin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	traefik "github.com/sablierapp/sablier-traefik-plugin"
	"github.com/sablierapp/sablier/client"
)

var fals bool = false
var tru bool = true

// TestConfig_BuildParams checks the requests that reach Sablier when the built
// parameters are sent with the Sablier client.
func TestConfig_BuildParams(t *testing.T) {
	type fields struct {
		SablierURL      string
		Names           string
		Group           string
		SessionDuration string
		Dynamic         *traefik.DynamicConfiguration
		Blocking        *traefik.BlockingConfiguration
	}
	tests := []struct {
		name   string
		fields fields
		// wantDynamic and wantBlocking are the path and query Sablier gets for
		// each strategy, empty when the strategy is not configured.
		wantDynamic  string
		wantBlocking string
		wantErr      bool
	}{
		{
			name: "dynamic session with required values",
			fields: fields{
				SablierURL: "http://sablier:10000",
				Names:      "nginx , apache",
				Dynamic:    &traefik.DynamicConfiguration{},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache",
			wantErr:     false,
		},
		{
			name: "dynamic session with default values",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic:         &traefik.DynamicConfiguration{},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache&session_duration=1m",
			wantErr:     false,
		},
		{
			name: "dynamic session with group",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Group:           "default",
				SessionDuration: "1m",
				Dynamic:         &traefik.DynamicConfiguration{},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&group=default&session_duration=1m",
			wantErr:     false,
		},
		{
			name: "dynamic session with theme values",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic: &traefik.DynamicConfiguration{
					Theme: "hacker-terminal",
				},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache&session_duration=1m&theme=hacker-terminal",
			wantErr:     false,
		},
		{
			name: "dynamic session with theme and display name values",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic: &traefik.DynamicConfiguration{
					Theme:       "hacker-terminal",
					DisplayName: "Hello World!",
				},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=Hello+World%21&names=nginx&names=apache&session_duration=1m&theme=hacker-terminal",
			wantErr:     false,
		},
		{
			name: "dynamic session with invalid session duration",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "invalid",
				Dynamic:         &traefik.DynamicConfiguration{},
			},
			wantErr: true,
		},
		{
			name: "dynamic session with refresh frequency",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic: &traefik.DynamicConfiguration{
					RefreshFrequency: "1m",
				},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache&refresh_frequency=1m&session_duration=1m",
			wantErr:     false,
		},
		{
			name: "dynamic session with invalid refresh frequency",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic: &traefik.DynamicConfiguration{
					RefreshFrequency: "invalid",
				},
			},
			wantErr: true,
		},
		{
			name: "dynamic session with show details to true",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic: &traefik.DynamicConfiguration{
					ShowDetails:      &tru,
					RefreshFrequency: "1m",
				},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache&refresh_frequency=1m&session_duration=1m&show_details=true",
			wantErr:     false,
		},
		{
			name: "dynamic session with show details to false",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic: &traefik.DynamicConfiguration{
					ShowDetails:      &fals,
					RefreshFrequency: "1m",
				},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache&refresh_frequency=1m&session_duration=1m&show_details=false",
			wantErr:     false,
		},
		{
			name: "dynamic session without show details set",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic: &traefik.DynamicConfiguration{
					ShowDetails:      nil,
					RefreshFrequency: "1m",
				},
			},
			wantDynamic: "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache&refresh_frequency=1m&session_duration=1m",
			wantErr:     false,
		},
		{
			name: "blocking session with required values",
			fields: fields{
				SablierURL: "http://sablier:10000",
				Names:      "nginx , apache",
				Blocking:   &traefik.BlockingConfiguration{},
			},
			wantBlocking: "/api/strategies/blocking?names=nginx&names=apache",
			wantErr:      false,
		},
		{
			name: "blocking session with default values",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Blocking:        &traefik.BlockingConfiguration{},
			},
			wantBlocking: "/api/strategies/blocking?names=nginx&names=apache&session_duration=1m",
			wantErr:      false,
		},
		{
			name: "blocking session with group",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Group:           "default",
				SessionDuration: "1m",
				Blocking:        &traefik.BlockingConfiguration{},
			},
			wantBlocking: "/api/strategies/blocking?group=default&session_duration=1m",
			wantErr:      false,
		},
		{
			name: "blocking session with timeout value",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Blocking: &traefik.BlockingConfiguration{
					Timeout: "5m",
				},
			},
			wantBlocking: "/api/strategies/blocking?names=nginx&names=apache&session_duration=1m&timeout=5m",
			wantErr:      false,
		},
		{
			name: "blocking session with invalid timeout value",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Blocking: &traefik.BlockingConfiguration{
					Timeout: "invalid",
				},
			},
			wantErr: true,
		},
		{
			name: "both strategies defined is the auto mode",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx , apache",
				SessionDuration: "1m",
				Dynamic:         &traefik.DynamicConfiguration{},
				Blocking:        &traefik.BlockingConfiguration{},
			},
			wantDynamic:  "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx&names=apache&session_duration=1m",
			wantBlocking: "/api/strategies/blocking?names=nginx&names=apache&session_duration=1m",
		},
		{
			name: "names and group returns error",
			fields: fields{
				SablierURL: "http://sablier:10000",
				Names:      "nginx",
				Group:      "default",
				Dynamic:    &traefik.DynamicConfiguration{},
			},
			wantErr: true,
		},
		{
			name: "no names and no group returns error",
			fields: fields{
				SablierURL: "http://sablier:10000",
				Dynamic:    &traefik.DynamicConfiguration{},
			},
			wantErr: true,
		},
		{
			name: "no names and no group returns error for blocking",
			fields: fields{
				SablierURL: "http://sablier:10000",
				Blocking:   &traefik.BlockingConfiguration{},
			},
			wantErr: true,
		},
		{
			name: "no strategy configured is the auto mode with defaults",
			fields: fields{
				SablierURL: "http://sablier:10000",
				Names:      "nginx",
			},
			wantDynamic:  "/api/strategies/dynamic?display_name=sablier-middleware&names=nginx",
			wantBlocking: "/api/strategies/blocking?names=nginx",
		},
		{
			name: "empty sablier URL returns error",
			fields: fields{
				SablierURL: "",
				Names:      "nginx",
				Dynamic:    &traefik.DynamicConfiguration{},
			},
			wantErr: true,
		},
		{
			name: "blocking session with invalid session duration",
			fields: fields{
				SablierURL:      "http://sablier:10000",
				Names:           "nginx",
				SessionDuration: "invalid",
				Blocking:        &traefik.BlockingConfiguration{},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := &traefik.Config{
				SablierURL:      tt.fields.SablierURL,
				Names:           tt.fields.Names,
				Group:           tt.fields.Group,
				SessionDuration: tt.fields.SessionDuration,
				Dynamic:         tt.fields.Dynamic,
				Blocking:        tt.fields.Blocking,
			}

			dynamic, blocking, err := c.BuildParams("sablier-middleware")
			if (err != nil) != tt.wantErr {
				t.Fatalf("Config.BuildParams() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}

			gotDynamic, gotBlocking := "", ""
			if dynamic != nil {
				gotDynamic = sentRequest(t, func(c *client.Client) (*client.Response, error) {
					return c.StartDynamic(context.Background(), *dynamic)
				})
			}
			if blocking != nil {
				gotBlocking = sentRequest(t, func(c *client.Client) (*client.Response, error) {
					return c.StartBlocking(context.Background(), *blocking)
				})
			}
			if gotDynamic != tt.wantDynamic {
				t.Errorf("dynamic request = %q, want %q", gotDynamic, tt.wantDynamic)
			}
			if gotBlocking != tt.wantBlocking {
				t.Errorf("blocking request = %q, want %q", gotBlocking, tt.wantBlocking)
			}
		})
	}
}

// sentRequest returns the path and query of the request that call sends to Sablier.
func sentRequest(t *testing.T, call func(*client.Client) (*client.Response, error)) string {
	t.Helper()

	var got string
	sablier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.RequestURI()
	}))
	defer sablier.Close()

	c, err := client.New(sablier.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(c); err != nil {
		t.Fatal(err)
	}
	return got
}

func TestStringOrStringSlice_UnmarshalJSON(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  traefik.StringOrStringSlice
	}{
		{
			name:  "single string value (backward-compatible)",
			input: `"curl"`,
			want:  traefik.StringOrStringSlice{"curl"},
		},
		{
			name:  "array of strings (native list form)",
			input: `["curl","(?i)uptimerobot","gitlab-runner"]`,
			want:  traefik.StringOrStringSlice{"curl", "(?i)uptimerobot", "gitlab-runner"},
		},
		{
			name:  "single-element array",
			input: `["curl"]`,
			want:  traefik.StringOrStringSlice{"curl"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got traefik.StringOrStringSlice
			if err := json.Unmarshal([]byte(tt.input), &got); err != nil {
				t.Fatalf("UnmarshalJSON() error = %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("UnmarshalJSON() = %v, want %v", got, tt.want)
			}
		})
	}
}
