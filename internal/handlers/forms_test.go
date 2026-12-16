//go:build dev

package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/RickyHaase/nixOS-immich-webui/internal/config"
	"github.com/RickyHaase/nixOS-immich-webui/internal/templates"
)

func TestRenderedFormsExposeFieldsHandledByPostRoutes(t *testing.T) {
	useIsolatedDevConfig(t)

	systemHandler := NewSystemHandler(templates.FS)

	dashboard := httptest.NewRecorder()
	systemHandler.HandleRoot(dashboard, httptest.NewRequest(http.MethodGet, "/", nil))
	assertStatus(t, dashboard, http.StatusOK)
	for _, field := range []string{"select-disk", "verify-backup"} {
		assertContains(t, dashboard.Body.String(), `name="`+field+`"`)
	}
	assertContains(t, dashboard.Body.String(), `action="/backup"`)

	settings := httptest.NewRecorder()
	systemHandler.HandleConfig(settings, httptest.NewRequest(http.MethodGet, "/config", nil))
	assertStatus(t, settings, http.StatusOK)
	for _, field := range []string{
		"timezone",
		"auto-updates",
		"update-time",
		"tailscale",
		"tailscale-authkey",
		"cloudflared",
		"cloudflared-token",
		"gmail-address",
		"gmail-password",
		"ml-model",
		"oauth-enabled",
		"password-login",
		"oauth-client-id",
		"oauth-client-secret",
		"oauth-issuer-url",
		"oauth-public-domain",
	} {
		assertContains(t, settings.Body.String(), `name="`+field+`"`)
	}
	for _, route := range []string{"/save", "/email", "/mlmodel", "/oauth"} {
		assertContains(t, settings.Body.String(), `action="`+route+`"`)
	}
}

func TestSystemSettingsFormPersistsEverySubmittedField(t *testing.T) {
	useIsolatedDevConfig(t)

	form := url.Values{
		"timezone":          {"America/Chicago"},
		"auto-updates":      {"false"},
		"update-time":       {"22:15"},
		"tailscale":         {"true"},
		"tailscale-authkey": {"tskey-auth-0123456789-abcdefghij"},
		"cloudflared":       {"true"},
		"cloudflared-token": {"eyJ" + strings.Repeat("x", 100)},
	}
	response := httptest.NewRecorder()
	NewSystemHandler(templates.FS).HandleSave(response, postForm("/save", form))
	assertStatus(t, response, http.StatusOK)

	data, err := os.ReadFile(filepath.Join("test", "nixos", "nixconfig.json.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	var saved config.ConfigVariables
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.System.TimeZone != "America/Chicago" ||
		saved.System.AutoUpgrade ||
		saved.System.UpgradeTime != "22:15" ||
		saved.System.UpgradeLower != "22:45" ||
		saved.System.UpgradeUpper != "23:15" ||
		!saved.RemoteAccess.Tailscale.Enable ||
		saved.RemoteAccess.Tailscale.AuthKey != form.Get("tailscale-authkey") ||
		!saved.RemoteAccess.Cloudflared.Enable ||
		saved.RemoteAccess.Cloudflared.Token != form.Get("cloudflared-token") {
		t.Fatalf("saved configuration does not match submitted fields: %+v", saved)
	}
}

func TestImmichFormsPersistEverySubmittedField(t *testing.T) {
	useIsolatedDevConfig(t)

	handler := NewImmichHandler(templates.FS)
	emailForm := url.Values{
		"gmail-address":  {"ops+ui@example.org"},
		"gmail-password": {"ui-test-app-password"},
	}
	emailResponse := httptest.NewRecorder()
	handler.HandleEmailPost(emailResponse, postForm("/email", emailForm))
	assertStatus(t, emailResponse, http.StatusOK)
	assertContains(t, emailResponse.Body.String(), `value="ops&#43;ui@example.org"`)
	assertContains(t, emailResponse.Body.String(), `placeholder="Password is set"`)

	mlForm := url.Values{"ml-model": {"ViT-B-16-SigLIP__webli"}}
	mlResponse := httptest.NewRecorder()
	handler.HandleMLModelPost(mlResponse, postForm("/mlmodel", mlForm))
	assertStatus(t, mlResponse, http.StatusOK)
	assertContains(t, mlResponse.Body.String(), `value="ViT-B-16-SigLIP__webli"`)

	oauthForm := url.Values{
		"oauth-enabled":       {"true"},
		"password-login":      {"false"},
		"oauth-client-id":     {"test-client-12345"},
		"oauth-client-secret": {"ui-test-secret-longer-than-twenty"},
		"oauth-issuer-url":    {"https://team.cloudflareaccess.com"},
		"oauth-public-domain": {"photos.example.test"},
	}
	oauthResponse := httptest.NewRecorder()
	handler.HandleOAuthPost(oauthResponse, postForm("/oauth", oauthForm))
	assertStatus(t, oauthResponse, http.StatusOK)
	assertContains(t, oauthResponse.Body.String(), `value="test-client-12345"`)
	assertContains(t, oauthResponse.Body.String(), `value="https://team.cloudflareaccess.com"`)
	assertContains(t, oauthResponse.Body.String(), `value="photos.example.test"`)
	assertContains(t, oauthResponse.Body.String(), `placeholder="client secret is set"`)

	data, err := os.ReadFile(filepath.Join("test", "tank", "immich", "immich-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved config.ImmichConfig
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatal(err)
	}
	if !saved.Notifications.SMTP.Enabled ||
		saved.Notifications.SMTP.Transport.Username != emailForm.Get("gmail-address") ||
		saved.Notifications.SMTP.From != "Immich Server <ops+ui@example.org>" ||
		saved.Notifications.SMTP.Transport.Password != emailForm.Get("gmail-password") ||
		saved.MachineLearning.Clip.ModelName != mlForm.Get("ml-model") ||
		!saved.OAuth.Enabled ||
		saved.PasswordLogin.Enabled ||
		saved.OAuth.ClientId != oauthForm.Get("oauth-client-id") ||
		saved.OAuth.ClientSecret != oauthForm.Get("oauth-client-secret") ||
		saved.OAuth.IssuerUrl != oauthForm.Get("oauth-issuer-url") ||
		saved.OAuth.MobileRedirectUri != "https://photos.example.test/api/oauth/mobile-redirect" ||
		saved.Server.ExternalDomain != "https://photos.example.test" {
		t.Fatalf("saved Immich configuration does not match submitted fields: %+v", saved)
	}
}

func TestBackupFormParserReadsDiskAndChecksumFields(t *testing.T) {
	form := url.Values{
		"select-disk":   {"/dev/disk/by-id/test-usb"},
		"verify-backup": {"true"},
	}
	disk, verifyChecksum, err := parseBackupForm(postForm("/backup", form))
	if err != nil {
		t.Fatal(err)
	}
	if disk != form.Get("select-disk") || !verifyChecksum {
		t.Fatalf("parsed backup form = (%q, %t), want (%q, true)", disk, verifyChecksum, form.Get("select-disk"))
	}

	form.Del("verify-backup")
	_, verifyChecksum, err = parseBackupForm(postForm("/backup", form))
	if err != nil {
		t.Fatal(err)
	}
	if verifyChecksum {
		t.Fatal("omitted checksum checkbox should be false")
	}
}

func useIsolatedDevConfig(t *testing.T) {
	t.Helper()

	originalDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	_, testFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("failed to locate test source file")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(testFile), "..", ".."))
	tempRoot := t.TempDir()

	for _, fixture := range []string{
		filepath.Join("test", "nixos", "nixconfig.json"),
		filepath.Join("test", "tank", "immich", "immich-config.json"),
	} {
		source := filepath.Join(repoRoot, fixture)
		destination := filepath.Join(tempRoot, fixture)
		if err := os.MkdirAll(filepath.Dir(destination), 0700); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(source)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(destination, data, 0600); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.Chdir(tempRoot); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(originalDir); err != nil {
			t.Errorf("restore working directory: %v", err)
		}
	})
}

func postForm(path string, values url.Values) *http.Request {
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return request
}

func assertStatus(t *testing.T, response *httptest.ResponseRecorder, want int) {
	t.Helper()
	if response.Code != want {
		t.Fatalf("response status = %d, want %d; body: %s", response.Code, want, response.Body.String())
	}
}

func assertContains(t *testing.T, value, want string) {
	t.Helper()
	if !strings.Contains(value, want) {
		t.Fatalf("response does not contain %q", want)
	}
}
