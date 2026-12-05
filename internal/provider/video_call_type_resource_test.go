package provider

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/acctest"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// Per-process random suffix, like the channel type test, so parallel runs don't collide.
var acctestAdminGrants []string

var acctestVideoCallTypeName = "tf_acctest_vct_" + acctest.RandStringFromCharSet(8, acctest.CharSetAlpha)

// TestAccVideoCallTypeResource runs create, import, update and destroy against the
// live app (TF_ACC only).
func TestAccVideoCallTypeResource(t *testing.T) {
	resource.Test(t, resource.TestCase{
		PreCheck:                 func() { testAccPreCheck(t) },
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		CheckDestroy:             testAccCheckVideoCallTypeDestroy,
		Steps: []resource.TestStep{
			{
				Config: testAccVideoCallTypeConfig(600, "speaker"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr("getstream_video_call_type.test", "name", acctestVideoCallTypeName),
					testAccCheckVideoCallTypeLive(600, "speaker"),
				),
			},
			{
				ResourceName:                         "getstream_video_call_type.test",
				ImportState:                          true,
				ImportStateId:                        acctestVideoCallTypeName,
				ImportStateVerify:                    true,
				ImportStateVerifyIdentifierAttribute: "name",
				ImportStateVerifyIgnore:              []string{"settings", "notification_settings", "grants"},
			},
			{
				Config: testAccVideoCallTypeConfig(1200, "earpiece"),
				Check:  testAccCheckVideoCallTypeLive(1200, "earpiece"),
			},
		},
	})
}

func testAccVideoCallTypeConfig(maxSeconds int, device string) string {
	return fmt.Sprintf(`
provider "getstream" {}

resource "getstream_video_call_type" "test" {
  name = %[1]q
  settings = jsonencode({
    limits = { max_duration_seconds = %[2]d }
    ring   = { missed_call_timeout_ms = 15000 }
    audio  = { default_device = %[3]q }
  })
  grants = { user = ["create-call", "join-call", "read-call"] }
}
`, acctestVideoCallTypeName, maxSeconds, device)
}

// testAccCheckVideoCallTypeLive reads the call type with its own client and checks
// the configured keys landed and the ones left out of each category survived.
func testAccCheckVideoCallTypeLive(maxSeconds float64, device string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		c := newVideoClient(firstEnv(envAPIKeyNames), firstEnv(envAPISecretNames))
		got, err := pollConsistent(context.Background(), func(ctx context.Context) (*callTypeResponse, error) {
			return c.getCallType(ctx, acctestVideoCallTypeName)
		}, func(ct *callTypeResponse) bool {
			l, _ := ct.Settings["limits"].(map[string]any)
			return l["max_duration_seconds"] == maxSeconds
		})
		if err != nil {
			return err
		}
		ring, _ := got.Settings["ring"].(map[string]any)
		audio, _ := got.Settings["audio"].(map[string]any)
		switch {
		case got.Settings["limits"].(map[string]any)["max_duration_seconds"] != maxSeconds:
			return fmt.Errorf("limits = %v", got.Settings["limits"])
		case ring["missed_call_timeout_ms"] != 15000.0:
			return fmt.Errorf("ring = %v", ring)
		case ring["incoming_call_timeout_ms"] == 0.0 || ring["incoming_call_timeout_ms"] == nil:
			return fmt.Errorf("ring lost its unconfigured keys: %v", ring)
		case audio["default_device"] != device:
			return fmt.Errorf("audio = %v", audio)
		case !sameSet(got.Grants["user"], []string{"create-call", "join-call", "read-call"}):
			return fmt.Errorf("user grants = %v", got.Grants["user"])
		case len(got.Grants["admin"]) == 0:
			return fmt.Errorf("admin grants lost: %v", got.Grants)
		}
		// The unmanaged admin role must not change between steps.
		if acctestAdminGrants == nil {
			acctestAdminGrants = got.Grants["admin"]
		} else if !sameSet(got.Grants["admin"], acctestAdminGrants) {
			return fmt.Errorf("admin grants changed: %v → %v", acctestAdminGrants, got.Grants["admin"])
		}
		return nil
	}
}

func testAccCheckVideoCallTypeDestroy(s *terraform.State) error {
	c := newVideoClient(firstEnv(envAPIKeyNames), firstEnv(envAPISecretNames))
	// Reads lag writes (#17): wait for the not-found rather than trusting one read.
	deadline := time.Now().Add(consistencyBudget)
	for {
		_, err := c.getCallType(context.Background(), acctestVideoCallTypeName)
		switch {
		case isNotFound(err):
			return nil
		case err != nil:
			return err
		case time.Now().After(deadline):
			return fmt.Errorf("video call type %q still exists after destroy", acctestVideoCallTypeName)
		}
		time.Sleep(time.Second)
	}
}
