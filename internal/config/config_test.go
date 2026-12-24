package config

import (
	"strings"
	"testing"
)

func TestGitHubApp(t *testing.T) {
	for in, want := range map[string]string{
		"{name: g, kind: github, app: {id: 123456, key_file: /k}}":                                "",
		"{name: g, kind: github, app: {id: Iv1.abc, installation_id: 7, key_file: /k}}":           "",
		"{name: g, kind: github, token_file: /t}":                                                 "",
		"{name: g, kind: github, app: {id: 1}}":                                                   "needs id and key_file",
		"{name: g, kind: github, app: {key_file: /k}}":                                            "needs id and key_file",
		"{name: g, kind: github, token_file: /t, app: {id: 1, key_file: /k}}":                     "keep one",
		"{name: g, kind: gitlab, app: {id: 1, key_file: /k}}":                                     "github only",
		"{name: g, kind: github, app: {id: 1, key_file: /k, private_key: 'never in the config'}}": "private_key",
	} {
		c, err := Parse([]byte("sources: [" + in + "]"))
		if (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", in, err, want)
		}
		if err == nil && c.Sources[0].App != nil && c.Sources[0].App.ID == "" {
			t.Errorf("%s: id lost", in)
		}
	}
}
