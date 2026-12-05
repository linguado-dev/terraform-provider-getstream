package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var (
	_ resource.Resource                = &videoCallTypeResource{}
	_ resource.ResourceWithConfigure   = &videoCallTypeResource{}
	_ resource.ResourceWithImportState = &videoCallTypeResource{}
)

func NewVideoCallTypeResource() resource.Resource {
	return &videoCallTypeResource{}
}

type videoCallTypeResource struct {
	client *videoClient
}

// videoCallTypeModel: settings and notification_settings are JSON objects, grants a
// role → permissions map. Each manages only the keys (roles) it names.
type videoCallTypeModel struct {
	Name                 types.String `tfsdk:"name"`
	Settings             types.String `tfsdk:"settings"`
	NotificationSettings types.String `tfsdk:"notification_settings"`
	Grants               types.Map    `tfsdk:"grants"`
}

var grantsElemType = types.SetType{ElemType: types.StringType}

func (r *videoCallTypeResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_video_call_type"
}

func (r *videoCallTypeResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	partial := " Only the keys present are managed: a key you leave out keeps whatever the app has, and removing a key from the configuration stops managing it without resetting it."
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manage a GetStream.io **Video** call type (Video API `/video/calltypes`). " +
			"A new call type starts from GetStream's defaults; `settings`, `notification_settings` and `grants` override parts of it." +
			"\n\nGetStream replaces a whole settings category (`ring`, `audio`, ...) on update, so the provider reads the live call type and merges your keys into each category it sends.",
		Attributes: map[string]schema.Attribute{
			"name": schema.StringAttribute{
				Required:            true,
				MarkdownDescription: "Call type name, e.g. `default` or `audio_room`. This is the identifier; renaming forces replacement.",
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace()},
			},
			"settings": schema.StringAttribute{
				Optional: true,
				MarkdownDescription: "Call settings as a JSON object (use `jsonencode`), e.g. `jsonencode({ limits = { max_duration_seconds = 600 } })`." +
					partial + " Arrays are compared whole.",
				Validators: []validator.String{jsonObjectValidator{}},
			},
			"notification_settings": schema.StringAttribute{
				Optional:            true,
				MarkdownDescription: "Notification settings as a JSON object (use `jsonencode`)." + partial,
				Validators:          []validator.String{jsonObjectValidator{}},
			},
			"grants": schema.MapAttribute{
				Optional:    true,
				ElementType: grantsElemType,
				MarkdownDescription: "Permissions per role, e.g. `{ user = [\"create-call\", \"join-call\"] }`. " +
					"Each role listed gets exactly these permissions; roles not listed keep theirs.",
			},
		},
	}
}

func (r *videoCallTypeResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	pd, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *providerData, got: %T. Please report this issue to the provider developers.", req.ProviderData))
		return
	}
	r.client = pd.requireVideoClient(resp.Diagnostics.AddError)
}

func (r *videoCallTypeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data videoCallTypeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := data.Name.ValueString()
	tflog.Debug(ctx, "Creating video call type on GetStream.io", map[string]any{"name": name})
	got, err := r.client.createCallType(ctx, name)
	if err != nil {
		resp.Diagnostics.AddError("Error creating video call type", err.Error())
		return
	}
	var sent *sentParts
	if got, sent, err = r.applyDesired(ctx, data, got); err != nil {
		// Roll back so the resource isn't half-made: state would only taint it, and
		// the next apply would replace it anyway.
		msg := fmt.Sprintf("%q was created but configuring it failed, so it was deleted again: %s", name, err)
		if derr := r.client.deleteCallType(ctx, name); derr != nil && !isNotFound(derr) {
			msg = fmt.Sprintf("%q was created but configuring it failed (%s), and deleting it failed too (%s): remove it or import it before the next apply", name, err, derr)
		}
		resp.Diagnostics.AddError("Error configuring video call type", msg)
		return
	}
	resp.Diagnostics.Append(r.setFromRemote(ctx, &resp.State, got, data)...)
	markWritten(ctx, resp.Private, time.Now(), videoCallTypeFingerprint(data))
	recordSent(ctx, nil, resp.Private, time.Now(), sent)
}

func (r *videoCallTypeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data videoCallTypeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := data.Name.ValueString()
	read := func(c context.Context) (*callTypeResponse, error) { return r.client.getCallType(c, name) }

	var got *callTypeResponse
	var err error
	if want, ok := recentWrite(ctx, req.Private, time.Now()); ok {
		got, err = pollConsistent(ctx, read, func(g *callTypeResponse) bool {
			m, d := videoCallTypeFromRemote(ctx, g, data)
			return !d.HasError() && videoCallTypeFingerprint(m) == want
		})
	} else {
		got, err = read(ctx)
	}
	if err != nil {
		if isNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Error reading video call type", err.Error())
		return
	}
	resp.Diagnostics.Append(r.setFromRemote(ctx, &resp.State, got, data)...)
}

func (r *videoCallTypeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var data videoCallTypeModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	name := data.Name.ValueString()
	tflog.Debug(ctx, "Updating video call type on GetStream.io", map[string]any{"name": name})
	// The update merges into this read, so it must not be a stale replica (#17): right
	// after our own PUTs, wait until the read shows everything they sent, and refuse
	// otherwise. This checks what was sent, not the current configuration, which may
	// no longer name those keys.
	read := func(c context.Context) (*callTypeResponse, error) { return r.client.getCallType(c, name) }
	var current *callTypeResponse
	var err error
	if last, ok := recentSent(ctx, req.Private, time.Now()); ok {
		current, err = pollConsistent(ctx, read, last.shownBy)
		if err == nil && !last.shownBy(current) {
			resp.Diagnostics.AddError("Error reading video call type before update",
				fmt.Sprintf("GetStream still returns %q without the previous apply's changes; retry in a minute so the update doesn't merge into stale settings", name))
			return
		}
	} else {
		current, err = read(ctx)
	}
	if err != nil {
		resp.Diagnostics.AddError("Error reading video call type before update", err.Error())
		return
	}
	got, sent, err := r.applyDesired(ctx, data, current)
	if err != nil {
		resp.Diagnostics.AddError("Error updating video call type", err.Error())
		return
	}
	resp.Diagnostics.Append(r.setFromRemote(ctx, &resp.State, got, data)...)
	markWritten(ctx, resp.Private, time.Now(), videoCallTypeFingerprint(data))
	recordSent(ctx, req.Private, resp.Private, time.Now(), sent)
}

func (r *videoCallTypeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data videoCallTypeModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	tflog.Debug(ctx, "Deleting video call type on GetStream.io", map[string]any{"name": data.Name.ValueString()})
	if err := r.client.deleteCallType(ctx, data.Name.ValueString()); err != nil && !isNotFound(err) {
		resp.Diagnostics.AddError("Error deleting video call type", err.Error())
	}
}

// ImportState takes the call type name. Imported state manages no settings, so a
// configuration that sets some plans one in-place update that writes them.
func (r *videoCallTypeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resource.ImportStatePassthroughID(ctx, path.Root("name"), req, resp)
}

// applyDesired writes the configured parts merged into current, or returns current
// unchanged (and nil parts) when nothing is configured.
func (r *videoCallTypeResource) applyDesired(ctx context.Context, data videoCallTypeModel, current *callTypeResponse) (*callTypeResponse, *sentParts, error) {
	settings, notification, grants, err := videoCallTypeUpdate(ctx, data, current)
	if err != nil {
		return nil, nil, err
	}
	if settings == nil && notification == nil && grants == nil {
		return current, nil, nil
	}
	got, err := r.client.updateCallType(ctx, data.Name.ValueString(), settings, notification, grants)
	if err != nil {
		return nil, nil, err
	}
	// Record every whole category the PUT replaced, as the response shows it: a later
	// update re-sends those categories whole, so a read must match all of their fields,
	// not just the configured ones.
	sent := &sentParts{Grants: grants}
	if settings != nil {
		sent.Settings = map[string]any{}
		for k := range settings {
			sent.Settings[k] = got.Settings[k]
		}
	}
	if notification != nil {
		sent.Notification = got.NotificationSettings
	}
	return got, sent, nil
}

func (r *videoCallTypeResource) setFromRemote(ctx context.Context, state interface {
	Set(context.Context, any) diag.Diagnostics
}, got *callTypeResponse, prior videoCallTypeModel) diag.Diagnostics {
	m, diags := videoCallTypeFromRemote(ctx, got, prior)
	if diags.HasError() {
		return diags
	}
	return append(diags, state.Set(ctx, &m)...)
}

// videoCallTypeUpdate builds the PUT body parts: each settings category the config
// touches, merged into the live one (GetStream replaces a category it receives whole);
// the notification settings merged whole; grants for the configured roles only.
func videoCallTypeUpdate(ctx context.Context, data videoCallTypeModel, current *callTypeResponse) (settings, notification map[string]any, grants map[string][]string, err error) {
	if current == nil {
		current = &callTypeResponse{}
	}
	if want, ok, e := decodeJSONObject(data.Settings); e != nil {
		return nil, nil, nil, fmt.Errorf("settings: %w", e)
	} else if ok && len(want) > 0 {
		settings = map[string]any{}
		for k, v := range want {
			// GetStream replaces a category whole: merging into a missing one would reset
			// its other fields, so refuse instead.
			if _, isObj := v.(map[string]any); isObj {
				if _, ok := current.Settings[k].(map[string]any); !ok {
					return nil, nil, nil, fmt.Errorf("settings: the live call type has no %q category to merge into; refusing to send a partial one", k)
				}
			}
			settings[k] = mergeJSON(current.Settings[k], v)
		}
	}
	if want, ok, e := decodeJSONObject(data.NotificationSettings); e != nil {
		return nil, nil, nil, fmt.Errorf("notification_settings: %w", e)
	} else if ok && len(want) > 0 {
		if current.NotificationSettings == nil {
			return nil, nil, nil, fmt.Errorf("notification_settings: the live call type has none to merge into; refusing to send a partial object")
		}
		notification, _ = mergeJSON(map[string]any(current.NotificationSettings), want).(map[string]any)
	}
	if !data.Grants.IsNull() && !data.Grants.IsUnknown() {
		g, d := grantsFromModel(ctx, data.Grants)
		if d.HasError() {
			return nil, nil, nil, fmt.Errorf("grants: %v", d)
		}
		if len(g) > 0 {
			grants = g
		}
	}
	return settings, notification, grants, nil
}

// videoCallTypeFromRemote maps a read onto the attributes prior manages: the live
// values at the keys (roles) prior names. A JSON value that is semantically unchanged
// keeps prior's spelling, so formatting never shows as drift.
func videoCallTypeFromRemote(ctx context.Context, got *callTypeResponse, prior videoCallTypeModel) (videoCallTypeModel, diag.Diagnostics) {
	var diags diag.Diagnostics
	m := videoCallTypeModel{Name: types.StringValue(got.Name), Settings: prior.Settings, NotificationSettings: prior.NotificationSettings, Grants: prior.Grants}
	if got.Name == "" {
		m.Name = prior.Name
	}
	var err error
	if m.Settings, err = projectJSONAttr(prior.Settings, got.Settings); err != nil {
		diags.AddAttributeError(path.Root("settings"), "Invalid settings JSON", err.Error())
	}
	if m.NotificationSettings, err = projectJSONAttr(prior.NotificationSettings, got.NotificationSettings); err != nil {
		diags.AddAttributeError(path.Root("notification_settings"), "Invalid notification_settings JSON", err.Error())
	}
	if !prior.Grants.IsNull() && !prior.Grants.IsUnknown() {
		roles := map[string]attr.Value{}
		for role := range prior.Grants.Elements() {
			perms := got.Grants[role]
			vals := make([]attr.Value, 0, len(perms))
			for _, p := range perms {
				vals = append(vals, types.StringValue(p))
			}
			set, d := types.SetValue(types.StringType, vals)
			diags.Append(d...)
			roles[role] = set
		}
		g, d := types.MapValue(grantsElemType, roles)
		diags.Append(d...)
		m.Grants = g
	}
	return m, diags
}

// videoCallTypeFingerprint hashes the JSON attributes by meaning, not spelling, so a
// read that projects to canonical JSON still matches a write configured with spacing.
func videoCallTypeFingerprint(m videoCallTypeModel) string {
	return fingerprint(m.Name, canonicalJSON(m.Settings), canonicalJSON(m.NotificationSettings), m.Grants)
}

func canonicalJSON(v types.String) types.String {
	obj, ok, err := decodeJSONObject(v)
	if err != nil || !ok {
		return v
	}
	b, err := json.Marshal(obj)
	if err != nil {
		return v
	}
	return types.StringValue(string(b))
}

func grantsFromModel(ctx context.Context, v types.Map) (map[string][]string, diag.Diagnostics) {
	out := map[string][]string{}
	var diags diag.Diagnostics
	for role, set := range v.Elements() {
		if set.IsNull() || set.IsUnknown() {
			// A null set would be sent as "no permissions"; [] says that explicitly.
			diags.AddAttributeError(path.Root("grants").AtMapKey(role), "Invalid grants",
				fmt.Sprintf("role %q has no permission set; use [] to clear its permissions", role))
		}
	}
	if diags.HasError() {
		return nil, diags
	}
	var raw map[string][]string
	diags.Append(v.ElementsAs(ctx, &raw, false)...)
	for role, perms := range raw {
		p := append([]string{}, perms...)
		sort.Strings(p)
		out[role] = p
	}
	return out, diags
}

// decodeJSONObject parses a known, non-null string attribute as a JSON object.
func decodeJSONObject(v types.String) (map[string]any, bool, error) {
	s, ok := knownString(v)
	if !ok {
		return nil, false, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, false, err
	}
	if m == nil {
		return nil, false, fmt.Errorf("must be a JSON object, not null")
	}
	return m, true, nil
}

// projectJSONAttr returns the live values at prior's keys, keeping prior's string
// when they are semantically equal. A null prior stays null (nothing managed).
func projectJSONAttr(prior types.String, live map[string]any) (types.String, error) {
	want, ok, err := decodeJSONObject(prior)
	if err != nil || !ok {
		return prior, err
	}
	got := projectJSON(map[string]any(live), want)
	if reflect.DeepEqual(got, any(want)) {
		return prior, nil
	}
	b, err := json.Marshal(got)
	if err != nil {
		return prior, err
	}
	return types.StringValue(string(b)), nil
}

// projectJSON keeps the parts of live that shape names. Objects recurse; anything
// else (scalars, arrays, null) is a leaf taken whole. A key live lacks becomes null,
// so it shows as drift and stays managed (only the configuration can drop a key).
func projectJSON(live, shape any) any {
	s, ok := shape.(map[string]any)
	if !ok {
		return live
	}
	l, _ := live.(map[string]any)
	out := map[string]any{}
	for k, sv := range s {
		out[k] = projectJSON(l[k], sv)
	}
	return out
}

// mergeJSON overlays over onto base: objects merge key by key, anything else replaces.
func mergeJSON(base, over any) any {
	o, ok := over.(map[string]any)
	if !ok {
		return over
	}
	b, _ := base.(map[string]any)
	out := make(map[string]any, len(b)+len(o))
	for k, v := range b {
		out[k] = v
	}
	for k, v := range o {
		out[k] = mergeJSON(b[k], v)
	}
	return out
}

// jsonObjectValidator rejects a known value that isn't a JSON object.
type jsonObjectValidator struct{}

func (jsonObjectValidator) Description(context.Context) string {
	return "value must be a JSON object"
}

func (v jsonObjectValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (jsonObjectValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if _, _, err := decodeJSONObject(req.ConfigValue); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid JSON object", "Expected a JSON object (use jsonencode): "+err.Error())
	}
}

// sentParts is what our PUTs inside the consistency window set: the whole settings
// categories and notification settings as the API echoed them, and grants roles. Kept in private state as "last_sent".
type sentParts struct {
	Unix         int64               `json:"t"`
	Settings     map[string]any      `json:"settings,omitempty"`
	Notification map[string]any      `json:"notification,omitempty"`
	Grants       map[string][]string `json:"grants,omitempty"`
}

const lastSentKey = "last_sent"

// shownBy reports whether a read has every value we sent.
func (p *sentParts) shownBy(g *callTypeResponse) bool {
	if g == nil {
		return false
	}
	if p.Settings != nil && !reflect.DeepEqual(projectJSON(map[string]any(g.Settings), p.Settings), any(p.Settings)) {
		return false
	}
	if p.Notification != nil && !reflect.DeepEqual(projectJSON(map[string]any(g.NotificationSettings), p.Notification), any(p.Notification)) {
		return false
	}
	for role, perms := range p.Grants {
		got := append([]string{}, g.Grants[role]...)
		sort.Strings(got)
		if !reflect.DeepEqual(got, perms) && !(len(got) == 0 && len(perms) == 0) {
			return false
		}
	}
	return true
}

// recentSent returns our PUTs' values if the last one is inside consistencyWindow.
func recentSent(ctx context.Context, p privateState, now time.Time) (*sentParts, bool) {
	if p == nil {
		return nil, false
	}
	b, d := p.GetKey(ctx, lastSentKey)
	if d.HasError() || len(b) == 0 {
		return nil, false
	}
	var s sentParts
	if json.Unmarshal(b, &s) != nil || s.Unix == 0 {
		return nil, false
	}
	age := now.Sub(time.Unix(s.Unix, 0))
	return &s, age >= -time.Minute && age < consistencyWindow
}

// recordSent adds this PUT's values to the ones still inside the window (a later PUT
// wins per category), so a stale read can't hide an earlier PUT's keys either. No PUT, no
// change: the previous record keeps guarding until it ages out.
func recordSent(ctx context.Context, prev privateState, next privateState, now time.Time, sent *sentParts) {
	if next == nil {
		return
	}
	acc := sentParts{}
	if old, ok := recentSent(ctx, prev, now); ok {
		acc = *old
	}
	if sent == nil {
		if acc.Unix == 0 {
			return
		}
	} else {
		acc.Unix = now.Unix()
		// A later PUT replaced these categories whole, so its echo replaces ours.
		for k, v := range sent.Settings {
			if acc.Settings == nil {
				acc.Settings = map[string]any{}
			}
			acc.Settings[k] = v
		}
		if sent.Notification != nil {
			acc.Notification = sent.Notification
		}
		for role, perms := range sent.Grants {
			if acc.Grants == nil {
				acc.Grants = map[string][]string{}
			}
			acc.Grants[role] = perms
		}
	}
	b, _ := json.Marshal(acc)
	if d := next.SetKey(ctx, lastSentKey, b); d.HasError() {
		tflog.Debug(ctx, "could not record sent values in private state", map[string]any{"diagnostics": d})
	}
}
