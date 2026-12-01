package main

import (
	"strings"
	"testing"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestManifestIsSyncState(t *testing.T) {
	m, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	if m.GetPresentation().GetDisplayName() != "Sync State" || len(m.GetHttpRoutes()) != 0 {
		t.Fatalf("presentation = %v", m.GetPresentation())
	}
	if !m.GetStayRunning() {
		t.Fatal("stay_running must be set: syncs run in the background after Run returns, and an idle stop would kill them")
	}
	caps := m.GetCapabilities()
	if len(caps) != 1 || caps[0].GetType() != "scheduled_task.v1" || caps[0].GetScheduledTask().GetDefaultTrigger().GetIntervalMs() != 300000 {
		t.Fatalf("capabilities = %v", caps)
	}
	if !m.GetMetadata().GetFields()["configuration_check"].GetBoolValue() {
		t.Fatal("Check connection must be enabled")
	}

	// One form, so the History Import switch can hide everything else.
	schemas := m.GetGlobalConfigSchema()
	if len(schemas) != 1 || schemas[0].GetKey() != "settings" {
		t.Fatalf("settings forms = %v", schemas)
	}
	form := schemas[0].GetAdminForm()
	fields := map[string]*pluginv1.AdminFormField{}
	for _, f := range form.GetFields() {
		fields[f.GetKey()] = f
	}
	// The History Import and Webhook Sync reminders are the form's header; nothing is hidden.
	if d := schemas[0].GetDescription(); !strings.Contains(d, "History Import") || !strings.Contains(d, "Webhook Sync") {
		t.Fatalf("form header = %q", schemas[0].GetDescription())
	}
	if fields["history_imported"] != nil {
		t.Fatal("the History imported switch should be gone")
	}
	for _, section := range form.GetSections() {
		if len(section.GetShowWhen()) != 0 {
			t.Fatalf("section %s is hidden behind a condition", section.GetKey())
		}
	}
	if !strings.HasPrefix(fields["silo_api_key"].GetDescription(), "Why is this required?") {
		t.Fatal("the Silo key must explain why it's required")
	}
	listed := map[string]bool{}
	for _, section := range form.GetSections() {
		for _, k := range section.GetFieldKeys() {
			listed[k] = true
		}
	}
	for key, f := range fields {
		if !listed[key] {
			t.Fatalf("field %s is outside every section, so it would show before the switch", key)
		}
		if strings.HasSuffix(key, "api_key") && (!f.GetSecret() || f.GetControl() != pluginv1.AdminFormControl_ADMIN_FORM_CONTROL_PASSWORD) {
			t.Fatalf("%s must be a secret password field", key)
		}
	}
	setup := m.GetPresentation().GetSetupMarkdown()
	for _, link := range []string{"(https://siloserver.org/docs/api-keys)", "(https://support.plex.tv/articles/204059436-finding-an-authentication-token-x-plex-token/)"} {
		if !strings.Contains(setup, link) {
			t.Fatalf("setup instructions missing link %s", link)
		}
	}
}
