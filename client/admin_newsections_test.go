package client

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	cfgType "github.com/0ceanslim/grain/config/types"
)

func renderSections(t *testing.T, sections ...AdminSection) string {
	t.Helper()
	SetEmbeddedWWW(os.DirFS(".."))
	rec := httptest.NewRecorder()
	renderAdmin(rec, AdminPageData{
		Title:      "admin",
		Owner:      strings.Repeat("ab", 32),
		Sections:   sections,
		KindLabels: KindLabels,
	})
	body := rec.Body.String()
	if rec.Code != 200 || strings.Contains(body, "Error executing template") || strings.Contains(body, "Error parsing") {
		t.Fatalf("render failed (%d): %.400s", rec.Code, body)
	}
	return body
}

// The database and server forms tell an unset list (use the default) from
// an empty one (feature off) with a "default" box.
func TestAdminDatabaseAndServerDefaults(t *testing.T) {
	body := renderSections(t,
		AdminSection{ID: "database", Title: "Database", Method: "grain_updatedatabase",
			Config: cfgType.DatabaseConfig{Path: "data", MapSizeMB: 4096}},
		AdminSection{ID: "server", Title: "Server", Method: "grain_updateserver",
			Config: cfgType.ServerSettings{Port: ":8181", TrustedProxies: cfgType.StringList{}}},
	)
	box := func(name string) string {
		i := strings.Index(body, `data-default-for="`+name+`"`)
		if i < 0 {
			t.Fatalf("%s default box missing", name)
		}
		return body[i : i+200]
	}
	if !strings.Contains(box("fulltext_kinds"), "checked") {
		t.Errorf("unset fulltext_kinds should check the default box")
	}
	if strings.Contains(box("trusted_proxies"), "checked") {
		t.Errorf("empty trusted_proxies should leave the default box unchecked")
	}
	if !strings.Contains(body, `name="max_filters_per_req"`) {
		t.Errorf("max_filters_per_req missing")
	}
}

func TestAdminUserSyncSection(t *testing.T) {
	body := renderSections(t,
		AdminSection{ID: "user_sync", Title: "User sync", Method: "grain_updateusersync", Pending: true,
			Config: UserSyncSectionData{Config: cfgType.UserSyncConfig{PublicUsers: "anyone", IntervalHours: 6}, WhitelistCount: 3}},
	)
	for _, want := range []string{`name="public_users"`, `value="anyone" selected`, `name="push"`, `name="since_days"`,
		`name="max_events_per_user"`, `name="interval_hours"`, "holds 3 pubkeys", "data-pending"} {
		if !strings.Contains(body, want) {
			t.Errorf("user sync form missing %q", want)
		}
	}
}

func TestAdminEnvNoteShown(t *testing.T) {
	body := renderSections(t,
		AdminSection{ID: "server", Title: "Server", Method: "grain_updateserver",
			EnvNote: "the listen address is set by SERVER_PORT", Config: cfgType.ServerSettings{Port: ":8181"}},
	)
	if !strings.Contains(body, "set by SERVER_PORT") {
		t.Errorf("env note missing")
	}
}

func TestLoggingComponentsKeepsUnknown(t *testing.T) {
	got := loggingComponents([]string{"made-up"})
	if got[len(got)-1] != "made-up" {
		t.Fatalf("unknown component dropped: %v", got)
	}
}
