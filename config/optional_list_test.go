package config

import (
	"encoding/json"
	"strings"
	"testing"

	cfgType "github.com/0ceanslim/grain/config/types"
	"gopkg.in/yaml.v3"
)

// An explicit empty list (search off, trust no proxy) must survive an
// admin save; an unset one must stay unset.
func TestOptionalListsRoundTrip(t *testing.T) {
	var c cfgType.ServerConfig
	c.Database.FulltextKinds = cfgType.IntList{}
	out, err := yaml.Marshal(withFileValues(c))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "fulltext_kinds: []") {
		t.Fatalf("empty fulltext_kinds dropped:\n%s", out)
	}
	if strings.Contains(string(out), "trusted_proxies") {
		t.Fatalf("unset trusted_proxies written:\n%s", out)
	}
	var back cfgType.ServerConfig
	if err := yaml.Unmarshal(out, &back); err != nil {
		t.Fatal(err)
	}
	if back.Database.FulltextKinds == nil || back.Server.TrustedProxies != nil {
		t.Fatalf("round trip lost the difference: %#v %#v", back.Database.FulltextKinds, back.Server.TrustedProxies)
	}

	var s cfgType.ServerSettings
	if err := json.Unmarshal([]byte(`{"trusted_proxies":[]}`), &s); err != nil || s.TrustedProxies == nil {
		t.Fatalf("JSON [] should decode to an empty list, got %#v", s.TrustedProxies)
	}
	s = cfgType.ServerSettings{}
	if err := json.Unmarshal([]byte(`{"trusted_proxies":null}`), &s); err != nil || s.TrustedProxies != nil {
		t.Fatalf("JSON null should decode to unset, got %#v", s.TrustedProxies)
	}
}

func TestEnvOverridesNotSaved(t *testing.T) {
	t.Setenv("SERVER_PORT", "9999")
	var c cfgType.ServerConfig
	c.Server.Port = ":8181"
	applyEnvironmentOverrides(&c)
	defer func() { envOverrides = map[string]envOverride{} }()
	if c.Server.Port != ":9999" {
		t.Fatalf("override not applied: %q", c.Server.Port)
	}
	if got := withFileValues(c).Server.Port; got != ":8181" {
		t.Fatalf("save would write %q, want the file's :8181", got)
	}
	c.Server.Port = ":7000" // changed in the admin form
	if got := withFileValues(c).Server.Port; got != ":7000" {
		t.Fatalf("admin change lost: %q", got)
	}
	if EnvOverrides()["server.port"] != "SERVER_PORT" {
		t.Fatalf("EnvOverrides = %v", EnvOverrides())
	}
}
