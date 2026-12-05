package provider

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// fakeStream emulates the GetStream endpoints the provider uses, including the Video
// API's quirks: a missing call type is a 400 "does not exist", a settings category in
// a PUT replaces the stored one whole (unset fields become zero), and ring timeouts
// under 5000 are rejected, as the live API does.
type fakeStream struct {
	mu     sync.Mutex
	secret string
	types  map[string]*callTypeResponse
	puts   []map[string]any
	// stale, when set, is what GET returns instead of the live call type (a lagging
	// replica) for staleLeft more reads; -1 means for every read.
	stale     *callTypeResponse
	staleLeft int
}

func deepCopy(ct *callTypeResponse) *callTypeResponse {
	b, _ := json.Marshal(ct)
	var out callTypeResponse
	_ = json.Unmarshal(b, &out)
	return &out
}

// serveStale makes GET return a copy of the live call type, changed by edit, for n reads.
func (f *fakeStream) serveStale(name string, n int, edit func(*callTypeResponse)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stale = deepCopy(f.types[name])
	edit(f.stale)
	f.staleLeft = n
}

func (f *fakeStream) putCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.puts)
}

func newFakeStream(secret string) *fakeStream {
	return &fakeStream{secret: secret, types: map[string]*callTypeResponse{}}
}

func fakeDefaults(name string) *callTypeResponse {
	return &callTypeResponse{
		Name: name,
		Settings: map[string]any{
			"ring":   map[string]any{"incoming_call_timeout_ms": 15000.0, "auto_cancel_timeout_ms": 15000.0, "missed_call_timeout_ms": 18000.0},
			"audio":  map[string]any{"default_device": "earpiece", "speaker_default_on": true, "mic_default_on": true},
			"limits": map[string]any{"max_duration_seconds": nil, "max_participants": nil},
		},
		NotificationSettings: map[string]any{"enabled": true, "call_ring": map[string]any{"enabled": true, "apns": map[string]any{"title": "ringing"}}},
		Grants: map[string][]string{
			"user":  {"create-call", "join-call", "read-call"},
			"admin": {"create-call", "end-call", "join-call", "read-call"},
		},
	}
}

func (f *fakeStream) writeErr(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": 4, "message": msg, "StatusCode": status})
}

func (f *fakeStream) validToken(tok string) bool {
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(f.secret))
	mac.Write([]byte(parts[0] + "." + parts[1]))
	return hmac.Equal([]byte(parts[2]), []byte(base64.RawURLEncoding.EncodeToString(mac.Sum(nil))))
}

func (f *fakeStream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/app" { // chat GetAppSettings, used by provider Configure
		_ = json.NewEncoder(w).Encode(map[string]any{"app": map[string]any{"name": "fake-app", "organization": "fake-org"}})
		return
	}
	if !f.validToken(r.Header.Get("Authorization")) || r.URL.Query().Get("api_key") == "" {
		f.writeErr(w, http.StatusUnauthorized, "bad auth")
		return
	}
	name, isItem := strings.CutPrefix(r.URL.Path, "/api/v2/video/calltypes/")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/api/v2/video/calltypes":
		var body struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		if _, ok := f.types[body.Name]; ok {
			f.writeErr(w, http.StatusBadRequest, "call type already exists")
			return
		}
		f.types[body.Name] = fakeDefaults(body.Name)
		_ = json.NewEncoder(w).Encode(f.types[body.Name])
	case !isItem:
		f.writeErr(w, http.StatusNotFound, "no route")
	case f.types[name] == nil:
		f.writeErr(w, http.StatusBadRequest, fmt.Sprintf("call type %s does not exist", name))
	case r.Method == http.MethodGet:
		if f.stale != nil && f.staleLeft != 0 {
			if f.staleLeft > 0 {
				f.staleLeft--
			}
			_ = json.NewEncoder(w).Encode(f.stale)
			return
		}
		_ = json.NewEncoder(w).Encode(f.types[name])
	case r.Method == http.MethodDelete:
		delete(f.types, name)
		_, _ = w.Write([]byte(`{}`))
	case r.Method == http.MethodPut:
		var body struct {
			Settings             map[string]any      `json:"settings"`
			NotificationSettings map[string]any      `json:"notification_settings"`
			Grants               map[string][]string `json:"grants"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.puts = append(f.puts, map[string]any{"settings": body.Settings})
		if ring, ok := body.Settings["ring"].(map[string]any); ok {
			for _, k := range []string{"incoming_call_timeout_ms", "auto_cancel_timeout_ms"} {
				if n, _ := ring[k].(float64); n < 5000 {
					f.writeErr(w, http.StatusBadRequest, "settings.ring."+k+" must be 5,000 or greater")
					return
				}
			}
		}
		ct := f.types[name]
		for k, v := range body.Settings {
			ct.Settings[k] = v // whole category, like GetStream
		}
		if body.NotificationSettings != nil {
			ct.NotificationSettings = body.NotificationSettings
		}
		for role, perms := range body.Grants {
			ct.Grants[role] = perms
		}
		_ = json.NewEncoder(w).Encode(ct)
	default:
		f.writeErr(w, http.StatusMethodNotAllowed, "method")
	}
}

func (f *fakeStream) get(name string) *callTypeResponse {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.types[name]
}

func TestVideoAPIErrorNotFound(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want bool
	}{
		{&videoAPIError{StatusCode: 400, Message: `GetCallType failed with error: "call type x does not exist"`}, true},
		{&videoAPIError{StatusCode: 404}, true},
		{fmt.Errorf("wrapped: %w", &videoAPIError{StatusCode: 404}), true},
		{&videoAPIError{StatusCode: 400, Message: "settings.ring.auto_cancel_timeout_ms must be 5,000 or greater"}, false},
		{&videoAPIError{StatusCode: 500, Message: "does not exist"}, false},
	}
	for _, tc := range cases {
		if got := isNotFound(tc.err); got != tc.want {
			t.Errorf("isNotFound(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestVideoClient_AuthAndErrors(t *testing.T) {
	fake := newFakeStream("s3cret")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv(envVideoURL, srv.URL)
	ctx := context.Background()

	c := newVideoClient("key", "s3cret")
	if _, err := c.getCallType(ctx, "nope"); !isNotFound(err) {
		t.Fatalf("missing call type: got %v, want not-found", err)
	}
	if _, err := c.createCallType(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	got, err := c.getCallType(ctx, "x")
	if err != nil || got.Name != "x" {
		t.Fatalf("get: %+v, %v", got, err)
	}
	if _, err := newVideoClient("key", "wrong").getCallType(ctx, "x"); err == nil || isNotFound(err) || !strings.Contains(err.Error(), "401") {
		t.Fatalf("bad secret: got %v, want a 401", err)
	}
	if err := c.deleteCallType(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	if err := c.deleteCallType(ctx, "x"); !isNotFound(err) {
		t.Fatalf("second delete: got %v, want not-found", err)
	}
}

func TestMergeAndProjectJSON(t *testing.T) {
	t.Parallel()
	base := map[string]any{"ring": map[string]any{"a": 1.0, "b": 2.0}, "x": []any{1.0}}
	got := mergeJSON(base, map[string]any{"ring": map[string]any{"b": 3.0}, "x": []any{}})
	want := map[string]any{"ring": map[string]any{"a": 1.0, "b": 3.0}, "x": []any{}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merge = %v, want %v", got, want)
	}
	if base["ring"].(map[string]any)["b"] != 2.0 {
		t.Error("merge mutated its base")
	}
	live := map[string]any{"ring": map[string]any{"a": 1.0, "b": 2.0}, "audio": map[string]any{"d": "x"}}
	proj := projectJSON(live, map[string]any{"ring": map[string]any{"b": 9.0, "gone": 1.0}})
	if !reflect.DeepEqual(proj, map[string]any{"ring": map[string]any{"b": 2.0, "gone": nil}}) {
		t.Errorf("project = %v", proj)
	}
}

// The PUT must carry each touched category whole (merged into live) and nothing else.
func TestVideoCallTypeUpdate_MergesTouchedCategories(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	current := fakeDefaults("normal-users")
	data := videoCallTypeModel{
		Name:                 types.StringValue("normal-users"),
		Settings:             types.StringValue(`{"ring":{"missed_call_timeout_ms":15000},"limits":{"max_duration_seconds":600}}`),
		NotificationSettings: types.StringNull(),
		Grants:               types.MapNull(grantsElemType),
	}
	settings, notification, grants, err := videoCallTypeUpdate(ctx, data, current)
	if err != nil {
		t.Fatal(err)
	}
	wantRing := map[string]any{"incoming_call_timeout_ms": 15000.0, "auto_cancel_timeout_ms": 15000.0, "missed_call_timeout_ms": 15000.0}
	if !reflect.DeepEqual(settings["ring"], wantRing) {
		t.Errorf("ring = %v, want %v", settings["ring"], wantRing)
	}
	if _, ok := settings["audio"]; ok {
		t.Error("audio is not configured and must not be sent")
	}
	if notification != nil || grants != nil {
		t.Errorf("unconfigured parts sent: notification=%v grants=%v", notification, grants)
	}
	if current.Settings["ring"].(map[string]any)["missed_call_timeout_ms"] != 18000.0 {
		t.Error("update mutated the live read")
	}

	none, n2, g2, err := videoCallTypeUpdate(ctx, videoCallTypeModel{Name: data.Name, Settings: types.StringNull(), NotificationSettings: types.StringNull(), Grants: types.MapNull(grantsElemType)}, current)
	if err != nil || none != nil || n2 != nil || g2 != nil {
		t.Errorf("nothing configured should send nothing: %v %v %v %v", none, n2, g2, err)
	}
}

func TestVideoCallTypeFromRemote(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	live := fakeDefaults("t")
	userGrants, _ := types.SetValue(types.StringType, []attr.Value{types.StringValue("join-call")})
	grants, _ := types.MapValue(grantsElemType, map[string]attr.Value{"user": userGrants})
	prior := videoCallTypeModel{
		Name:                 types.StringValue("t"),
		Settings:             types.StringValue(`{ "ring": { "missed_call_timeout_ms": 18000 } }`), // odd spacing on purpose
		NotificationSettings: types.StringNull(),
		Grants:               grants,
	}
	m, d := videoCallTypeFromRemote(ctx, live, prior)
	if d.HasError() {
		t.Fatal(d)
	}
	if m.Settings.ValueString() != prior.Settings.ValueString() {
		t.Errorf("semantically equal settings must keep the configured spelling, got %s", m.Settings)
	}
	if !m.NotificationSettings.IsNull() {
		t.Error("unmanaged notification_settings must stay null")
	}
	var g map[string][]string
	m.Grants.ElementsAs(ctx, &g, false)
	if len(g) != 1 || len(g["user"]) != 3 {
		t.Errorf("grants: want the live user role only, got %v", g)
	}

	live.Settings["ring"].(map[string]any)["missed_call_timeout_ms"] = 15000.0
	m, _ = videoCallTypeFromRemote(ctx, live, prior)
	if m.Settings.ValueString() != `{"ring":{"missed_call_timeout_ms":15000}}` {
		t.Errorf("drift: got %s", m.Settings)
	}
}

func TestJSONObjectValidator(t *testing.T) {
	t.Parallel()
	for in, ok := range map[string]bool{`{}`: true, `{"a":1}`: true, `[]`: false, `null`: false, `nope`: false} {
		_, _, err := decodeJSONObject(types.StringValue(in))
		if (err == nil) != ok {
			t.Errorf("%s: err=%v, want ok=%v", in, err, ok)
		}
	}
}

// TestVideoCallTypeResource_FakeLifecycle drives create → import → update → destroy
// through Terraform against fakeStream. It needs a terraform binary and is skipped
// without one (the unit CI job has none; the acceptance jobs do).
func TestVideoCallTypeResource_FakeLifecycle(t *testing.T) {
	if _, err := exec.LookPath("terraform"); err != nil && os.Getenv("TF_ACC_TERRAFORM_PATH") == "" {
		t.Skip("terraform not on PATH")
	}
	fake := newFakeStream("s3cret")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("STREAM_CHAT_URL", srv.URL)
	t.Setenv(envVideoURL, srv.URL)
	t.Setenv(envAppName, "")

	cfg := func(audio string) string {
		return fmt.Sprintf(`
provider "getstream" {
  api_key    = "key"
  api_secret = "s3cret"
}

resource "getstream_video_call_type" "test" {
  name = "normal-users"
  settings = jsonencode({
    limits = { max_duration_seconds = 600 }
    ring   = { missed_call_timeout_ms = 15000 }
    audio  = { default_device = %q }
  })
  grants = { user = ["create-call", "join-call"] }
}
`, audio)
	}
	check := func(device string) resource.TestCheckFunc {
		return func(*terraform.State) error {
			ct := fake.get("normal-users")
			if ct == nil {
				return fmt.Errorf("call type not created")
			}
			ring := ct.Settings["ring"].(map[string]any)
			audio := ct.Settings["audio"].(map[string]any)
			switch {
			case ct.Settings["limits"].(map[string]any)["max_duration_seconds"] != 600.0:
				return fmt.Errorf("limits: %v", ct.Settings["limits"])
			case ring["missed_call_timeout_ms"] != 15000.0 || ring["incoming_call_timeout_ms"] != 15000.0:
				return fmt.Errorf("ring not merged: %v", ring)
			case audio["default_device"] != device || audio["mic_default_on"] != true:
				return fmt.Errorf("audio not merged: %v", audio)
			case !sameSet(ct.Grants["user"], []string{"create-call", "join-call"}):
				return fmt.Errorf("user grants: %v", ct.Grants["user"])
			case !sameSet(ct.Grants["admin"], fakeDefaults("x").Grants["admin"]):
				return fmt.Errorf("unmanaged admin grants changed: %v", ct.Grants["admin"])
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy: func(*terraform.State) error {
			if fake.get("normal-users") != nil {
				return fmt.Errorf("call type still exists")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: cfg("speaker"), Check: check("speaker")},
			{
				ResourceName:                         "getstream_video_call_type.test",
				ImportState:                          true,
				ImportStateId:                        "normal-users",
				ImportStateVerify:                    true,
				ImportStateVerifyIdentifierAttribute: "name",
				ImportStateVerifyIgnore:              []string{"settings", "notification_settings", "grants"},
			},
			{Config: cfg("earpiece"), Check: check("earpiece")},
		},
	})
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	seen := map[string]int{}
	for _, x := range a {
		seen[x]++
	}
	for _, x := range b {
		if seen[x]--; seen[x] < 0 {
			return false
		}
	}
	return true
}

func TestGrantsFromModel_NullRoleRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	g, _ := types.MapValue(grantsElemType, map[string]attr.Value{"user": types.SetNull(types.StringType)})
	if _, d := grantsFromModel(ctx, g); !d.HasError() {
		t.Fatal("a null permission set must be rejected, not sent as 'no permissions'")
	}
	empty, _ := types.SetValue(types.StringType, []attr.Value{})
	g, _ = types.MapValue(grantsElemType, map[string]attr.Value{"user": empty})
	out, d := grantsFromModel(ctx, g)
	if d.HasError() || out["user"] == nil || len(out["user"]) != 0 {
		t.Fatalf("[] must clear the role explicitly: %v %v", out, d)
	}
}

func TestVideoClient_IncompleteResponseRejected(t *testing.T) {
	for _, body := range []string{`{}`, `null`, `{"name":"x"}`} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(body)) }))
		t.Setenv(envVideoURL, srv.URL)
		if _, err := newVideoClient("k", "s").getCallType(context.Background(), "x"); err == nil {
			t.Errorf("%s: an answer without the call type must be an error", body)
		}
		srv.Close()
	}
}

func TestVideoClient_RequestErrorRedactsKey(t *testing.T) {
	t.Setenv(envVideoURL, "http://[::1")
	_, err := newVideoClient("SECRETKEY", "s").getCallType(context.Background(), "x")
	if err == nil || strings.Contains(err.Error(), "SECRETKEY") {
		t.Fatalf("want an error without the key, got %v", err)
	}
}

// A create whose configuration the API rejects is rolled back, not left half-made.
func TestVideoCallTypeResource_FakeCreateRollback(t *testing.T) {
	if _, err := exec.LookPath("terraform"); err != nil && os.Getenv("TF_ACC_TERRAFORM_PATH") == "" {
		t.Skip("terraform not on PATH")
	}
	fake := newFakeStream("s3cret")
	srv := httptest.NewServer(fake)
	defer srv.Close()
	t.Setenv("STREAM_CHAT_URL", srv.URL)
	t.Setenv(envVideoURL, srv.URL)
	t.Setenv(envAppName, "")
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: `
provider "getstream" {
  api_key    = "key"
  api_secret = "s3cret"
}

resource "getstream_video_call_type" "test" {
  name     = "bad"
  settings = jsonencode({ ring = { incoming_call_timeout_ms = 100 } })
}
`,
			ExpectError: regexp.MustCompile(`deleted again`),
		}},
	})
	if fake.get("bad") != nil {
		t.Fatal("the rejected call type was left behind")
	}
}

func TestVideoCallTypeUpdate_RefusesMissingCategory(t *testing.T) {
	t.Parallel()
	current := fakeDefaults("t")
	delete(current.Settings, "ring")
	data := videoCallTypeModel{Name: types.StringValue("t"), Settings: types.StringValue(`{"ring":{"missed_call_timeout_ms":15000}}`),
		NotificationSettings: types.StringNull(), Grants: types.MapNull(grantsElemType)}
	if _, _, _, err := videoCallTypeUpdate(context.Background(), data, current); err == nil {
		t.Fatal("merging into a missing category would reset it; want an error")
	}
}

func TestVideoCallTypeFingerprint_IgnoresSpelling(t *testing.T) {
	t.Parallel()
	base := videoCallTypeModel{Name: types.StringValue("t"), NotificationSettings: types.StringNull(), Grants: types.MapNull(grantsElemType)}
	a, b := base, base
	a.Settings = types.StringValue(`{ "limits": { "max_duration_seconds": 600 } }`)
	b.Settings = types.StringValue(`{"limits":{"max_duration_seconds":600}}`)
	if videoCallTypeFingerprint(a) != videoCallTypeFingerprint(b) {
		t.Fatal("same JSON, different spelling, must fingerprint the same")
	}
}

// A managed key the API stops returning must stay managed (shown as null), so a later
// read that has it again projects it again.
func TestVideoCallTypeFromRemote_MissingKeyStaysManaged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	prior := videoCallTypeModel{Name: types.StringValue("t"), Settings: types.StringValue(`{"limits":{"max_duration_seconds":600}}`),
		NotificationSettings: types.StringNull(), Grants: types.MapNull(grantsElemType)}
	live := fakeDefaults("t")
	live.Settings["limits"] = map[string]any{}
	m, _ := videoCallTypeFromRemote(ctx, live, prior)
	if m.Settings.ValueString() != `{"limits":{"max_duration_seconds":null}}` {
		t.Fatalf("got %s", m.Settings)
	}
	live.Settings["limits"] = map[string]any{"max_duration_seconds": 600.0}
	if m2, _ := videoCallTypeFromRemote(ctx, live, m); m2.Settings.ValueString() != `{"limits":{"max_duration_seconds":600}}` {
		t.Fatalf("restored key not projected: %s", m2.Settings)
	}
}

// fakeProviderEnv points the provider at a fresh fakeStream and shortens the
// consistency budget so stale-read cases finish fast.
func fakeProviderEnv(t *testing.T) *fakeStream {
	t.Helper()
	if _, err := exec.LookPath("terraform"); err != nil && os.Getenv("TF_ACC_TERRAFORM_PATH") == "" {
		t.Skip("terraform not on PATH")
	}
	fake := newFakeStream("s3cret")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	t.Setenv("STREAM_CHAT_URL", srv.URL)
	t.Setenv(envVideoURL, srv.URL)
	t.Setenv(envAppName, "")
	b, w, m := consistencyBudget, consistencyBackoff, consistencyMaxWait
	consistencyBudget, consistencyBackoff, consistencyMaxWait = 1*time.Second, 10*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { consistencyBudget, consistencyBackoff, consistencyMaxWait = b, w, m })
	return fake
}

func fakeConfig(body string) string {
	return `
provider "getstream" {
  api_key    = "key"
  api_secret = "s3cret"
}

resource "getstream_video_call_type" "test" {
  name = "normal-users"
` + body + `
}
`
}

// The merge-base guard follows what was PUT, not the current configuration: set a
// key, stop managing settings, then change a sibling while the replica still shows the
// pre-PUT value. The update must refuse and send nothing, or its whole-category PUT
// would restore the old value.
func TestVideoCallTypeResource_FakeStaleMergeBaseRefused(t *testing.T) {
	fake := fakeProviderEnv(t)
	var putsBefore int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: fakeConfig(`settings = jsonencode({ audio = { default_device = "speaker" } })`)},
			{Config: fakeConfig(``)},
			{
				PreConfig: func() {
					fake.serveStale("normal-users", -1, func(ct *callTypeResponse) {
						ct.Settings["audio"].(map[string]any)["default_device"] = "earpiece"
					})
					putsBefore = fake.putCount()
				},
				Config:      fakeConfig(`settings = jsonencode({ audio = { mic_default_on = false } })`),
				ExpectError: regexp.MustCompile(`without the previous apply's changes`),
			},
			{
				// Checked here: after the last step the harness destroys the call type.
				PreConfig: func() {
					if n := fake.putCount(); n != putsBefore {
						t.Errorf("a refused update must send nothing; %d PUT(s) were sent", n-putsBefore)
					}
					if got := fake.get("normal-users").Settings["audio"].(map[string]any)["default_device"]; got != "speaker" {
						t.Errorf("default_device = %v, want speaker kept", got)
					}
					fake.serveStale("normal-users", 0, func(*callTypeResponse) {})
				},
				Config: fakeConfig(``),
			},
		},
	})
}

// A replica that catches up within the budget is waited for, and the update merges
// into the fresh values.
func TestVideoCallTypeResource_FakeStaleThenFresh(t *testing.T) {
	fake := fakeProviderEnv(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: fakeConfig(`settings = jsonencode({ audio = { default_device = "speaker" } })`)},
			{
				PreConfig: func() {
					fake.serveStale("normal-users", 3, func(ct *callTypeResponse) {
						ct.Settings["audio"].(map[string]any)["default_device"] = "earpiece"
					})
				},
				Config: fakeConfig(`settings = jsonencode({ audio = { default_device = "speaker", mic_default_on = false } })`),
				Check: func(*terraform.State) error {
					a := fake.get("normal-users").Settings["audio"].(map[string]any)
					if a["default_device"] != "speaker" || a["mic_default_on"] != false || a["speaker_default_on"] != true {
						return fmt.Errorf("audio = %v", a)
					}
					return nil
				},
			},
		},
	})
}

// notification_settings merges into the live object: a changed nested key lands,
// unconfigured siblings survive, and refresh shows no diff (checked by the harness).
func TestVideoCallTypeResource_FakeNotificationSettings(t *testing.T) {
	fake := fakeProviderEnv(t)
	check := func(enabled bool) resource.TestCheckFunc {
		return func(*terraform.State) error {
			n := fake.get("normal-users").NotificationSettings
			ring, _ := n["call_ring"].(map[string]any)
			apns, _ := ring["apns"].(map[string]any)
			switch {
			case ring["enabled"] != enabled:
				return fmt.Errorf("call_ring.enabled = %v", ring["enabled"])
			case n["enabled"] != true || apns["title"] != "ringing":
				return fmt.Errorf("unconfigured keys lost: %v", n)
			}
			return nil
		}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: fakeConfig(`notification_settings = jsonencode({ call_ring = { enabled = false } })`),
				Check: resource.ComposeAggregateTestCheckFunc(check(false),
					resource.TestCheckResourceAttr("getstream_video_call_type.test", "notification_settings", `{"call_ring":{"enabled":false}}`)),
			},
			{Config: fakeConfig(`notification_settings = jsonencode({ call_ring = { enabled = true } })`), Check: check(true)},
		},
	})
}

// The guard covers every field of a category the PUT replaced, not only the configured
// ones: a stale replica that differs in an unconfigured sibling must be refused too,
// or the next whole-category PUT would revert that sibling.
func TestVideoCallTypeResource_FakeStaleSiblingRefused(t *testing.T) {
	fake := fakeProviderEnv(t)
	var putsBefore int
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: fakeConfig(`settings = jsonencode({ audio = { default_device = "speaker" } })`)},
			{
				PreConfig: func() {
					fake.serveStale("normal-users", -1, func(ct *callTypeResponse) {
						ct.Settings["audio"].(map[string]any)["mic_default_on"] = false
					})
					putsBefore = fake.putCount()
				},
				Config:      fakeConfig(`settings = jsonencode({ audio = { default_device = "speaker", hifi_audio_enabled = true } })`),
				ExpectError: regexp.MustCompile(`without the previous apply's changes`),
			},
			{
				PreConfig: func() {
					if n := fake.putCount(); n != putsBefore {
						t.Errorf("a refused update must send nothing; %d PUT(s) were sent", n-putsBefore)
					}
					fake.serveStale("normal-users", 0, func(*callTypeResponse) {})
				},
				Config: fakeConfig(`settings = jsonencode({ audio = { default_device = "speaker" } })`),
			},
		},
	})
}
