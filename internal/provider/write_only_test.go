package provider

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfversion"
	"github.com/magodo/terraform-provider-ai/internal/protocol"
)

func TestAccResourceWriteOnly(t *testing.T) {
	h := newAccHarness(t)
	config := func(label, password string, version int) string {
		return h.providerBlock(true, false) + fmt.Sprintf(`
variable "password" {
  type      = string
  ephemeral = true
  sensitive = true
  default   = %q
}

resource "ai_resource" "example" {
  kind = "app"
  parent_id = "/scopes/prod"
  properties = {
    name    = "demo"
    profile = { label = %q }
  }
  properties_wo = { profile = { password = var.password } }
  properties_wo_version = %d
}
`, password, label, version)
	}
	check := func(password string, revision, version int) resource.TestCheckFunc {
		return func(s *terraform.State) error {
			item, ok := h.backend.GetItem("/scopes/prod/app/demo")
			if !ok || intFromAny(item["revision"]) != revision {
				return fmt.Errorf("expected revision %d, got %v", revision, item["revision"])
			}
			if got, _ := lookupDotPath(item, "profile.password"); got != password {
				return fmt.Errorf("unexpected remote password at revision %d", revision)
			}
			attrs := s.RootModule().Resources["ai_resource.example"].Primary.Attributes
			for key, val := range attrs {
				if strings.Contains(val, "private-value-") || strings.HasSuffix(key, ".password") {
					return fmt.Errorf("write-only field leaked into state at %s", key)
				}
			}
			if version == 0 && attrs["properties_wo_version"] == "" {
				return nil
			}
			if attrs["properties_wo_version"] != fmt.Sprint(version) {
				return fmt.Errorf("missing write-only version %d", version)
			}
			return nil
		}
	}
	checkWrites := func(want int) resource.TestCheckFunc {
		return func(_ *terraform.State) error {
			if got := h.countAgentCalls("ApplyResourceChange"); got != want {
				return fmt.Errorf("expected %d agent writes, got %d", want, got)
			}
			return nil
		}
	}
	const first, second = "private-value-one", "private-value-two"
	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks:   []tfversion.TerraformVersionCheck{tfversion.SkipBelow(tfversion.Version1_11_0)},
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			{
				Config:      strings.Replace(config("a", first, 1), "properties_wo_version = 1", "", 1),
				ExpectError: regexp.MustCompile(`Attribute "properties_wo_version" must be specified when "properties_wo" is\s+specified`),
			},
			{
				Config:      strings.Replace(config("a", first, 1), "properties_wo = { profile = { password = var.password } }", "", 1),
				ExpectError: regexp.MustCompile(`Attribute "properties_wo" must be specified when "properties_wo_version" is\s+specified`),
			},
			{
				Config:      strings.Replace(config("a", first, 1), "password =", "label =", 1),
				ExpectError: regexp.MustCompile("Overlapping properties"),
			},
			{Config: config("a", first, 1), Check: check(first, 1, 1)},
			// A changed secret alone is invisible to Terraform.
			{
				Config:           config("a", second, 1),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check:            check(first, 1, 1),
			},
			// An unrelated update must not replay the secret. It learns a PATCH recipe.
			{Config: config("b", second, 1), Check: check(first, 2, 1)},
			// The first rotation reuses the PATCH learned from the label update.
			{
				PreConfig: h.resetAgentLog,
				Config:    config("b", second, 2),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("ai_resource.example", plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeTestCheckFunc(check(second, 3, 2), checkWrites(0)),
			},
			// A warm, version-only PATCH must contain the new value, not the old one.
			{
				PreConfig: h.resetAgentLog,
				Config:    config("b", first, 3),
				Check:     resource.ComposeTestCheckFunc(check(first, 4, 3), checkWrites(0)),
			},
			// Recreate from the cached POST with a different password. A refresh
			// may need the agent to verify the 404; the write must not.
			{
				PreConfig: func() {
					h.resetAgentLog()
					h.backend.DeleteOutOfBand("/scopes/prod/app/demo")
				},
				Config: config("b", second, 3),
				Check:  resource.ComposeTestCheckFunc(check(second, 1, 3), checkWrites(0)),
			},
			// The cached create must have saved the mask: even an unrelated PATCH
			// that echoes the previous password must not leak it into state.
			{
				PreConfig: h.resetAgentLog,
				Config:    config("c", first, 3),
				Check:     resource.ComposeTestCheckFunc(check(second, 2, 3), checkWrites(0)),
			},
			// Removing both arguments must not clear the password or issue a PATCH.
			{
				Config: h.providerBlock(true, false) + `
resource "ai_resource" "example" {
  kind      = "app"
  parent_id = "/scopes/prod"
  properties = {
    name    = "demo"
    profile = { label = "c" }
  }
}
`,
				Check: check(second, 2, 0),
			},
		},
	})
}

func TestWriteOnlyPayloadPlaceholders(t *testing.T) {
	props, err := mergeWriteOnly(json.RawMessage(`{"profile":{"name":"one","tier":2}}`), json.RawMessage(`{"profile":{"password":"new"}}`))
	if err != nil {
		t.Fatal(err)
	}
	vars := fastPathVars{
		ID:              "/items/one",
		Properties:      props,
		PriorProperties: json.RawMessage(`{"profile":{"name":"one","tier":1}}`),
		Output:          json.RawMessage(`{"profile":{"extra":true,"name":"one","tier":1}}`),
	}
	for placeholder, want := range map[string]string{
		"{{properties_json}}": `{"profile":{"name":"one","password":"new","tier":2}}`,
		"{{patch_json}}":      `{"profile":{"password":"new","tier":2}}`,
		"{{merged_json}}":     `{"profile":{"extra":true,"name":"one","password":"new","tier":2}}`,
	} {
		argv, err := resolveFastPathArgsFor([]string{"tool", "{{id}}", placeholder}, cmdKindUpdate, vars)
		if err != nil || argv[1] != want {
			t.Errorf("%s: got %v, err=%v, want %s", placeholder, argv, err, want)
		}
	}
}

func TestFastPathLeaksWriteOnly(t *testing.T) {
	values := json.RawMessage(`{"profile":{"password":"a\"b"}}`)
	for _, tt := range []struct {
		fp   protocol.FastPath
		want bool
	}{
		{protocol.FastPath{UpdateCommand: []string{"tool", "{{patch_json}}"}}, false},
		{protocol.FastPath{UpdateCommand: []string{"tool", `--password=a"b`}}, true},
		{protocol.FastPath{Notes: `password is a"b`}, true},
	} {
		if got := fastPathLeaksWriteOnly(values, &tt.fp); got != tt.want {
			t.Errorf("%+v: got %v, want %v", tt.fp, got, tt.want)
		}
	}
	if fastPathLeaksWriteOnly(nil, &protocol.FastPath{Notes: "anything"}) {
		t.Error("no write-only values must never leak")
	}
}
