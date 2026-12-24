package provider

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/statecheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
	"github.com/hashicorp/terraform-plugin-testing/tfversion"
)

type accAgentLogEntry struct {
	Method      string `json:"method"`
	HasFallback bool   `json:"has_fallback"`
	HasFeedback bool   `json:"has_feedback"`
	HasNotes    bool   `json:"has_notes"`
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--mock-agent":
			os.Exit(runMockAgent(os.Args[2:]))
		case "--mock-http":
			os.Exit(runMockHTTP(os.Args[2:]))
		}
	}

	var tmpCache string
	if os.Getenv("TF_AI_CACHE_DIR") == "" {
		if dir, err := os.MkdirTemp("", "tf-ai-test-cache-*"); err == nil {
			tmpCache = dir
			_ = os.Setenv("TF_AI_CACHE_DIR", dir)
		}
	}
	code := m.Run()
	if tmpCache != "" {
		_ = os.RemoveAll(tmpCache)
	}
	os.Exit(code)
}

type accHarness struct {
	t         *testing.T
	backend   *accBackend
	agentPath string
	agentArgs []string
	logFile   string
}

func newAccHarness(t *testing.T) *accHarness {
	t.Helper()
	tmp := t.TempDir()
	logFile := filepath.Join(tmp, "agent_calls.jsonl")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("resolve test binary path: %v", err)
	}
	return &accHarness{
		t:         t,
		backend:   newAccBackend(t),
		agentPath: exe,
		agentArgs: []string{"--mock-agent", "--log", logFile},
		logFile:   logFile,
	}
}

func (h *accHarness) providerBlock(fastPath, flexible bool) string {
	argsJSON, _ := json.Marshal(h.agentArgs)
	return fmt.Sprintf(`
provider "ai" {
  fast_path           = %t
  flexible_properties = %t
  agent = {
    path = %q
    args = %s
  }
  settings = {
    platform = "acctest"
    test     = %q
    base_url = %q
  }
}
`, fastPath, flexible, h.agentPath, string(argsJSON), h.t.Name(), h.backend.URL())
}

func (h *accHarness) agentCalls() []accAgentLogEntry {
	h.t.Helper()
	f, err := os.Open(h.logFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		h.t.Fatalf("read agent log: %v", err)
	}
	defer f.Close()

	var entries []accAgentLogEntry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e accAgentLogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			h.t.Fatalf("decode agent log line %q: %v", line, err)
		}
		entries = append(entries, e)
	}
	return entries
}

func (h *accHarness) countAgentCalls(method string) int {
	n := 0
	for _, e := range h.agentCalls() {
		if method == "" || e.Method == method {
			n++
		}
	}
	return n
}

func (h *accHarness) resetAgentLog() {
	h.t.Helper()
	_ = os.Remove(h.logFile)
}

func accProtoV6ProviderFactories() map[string]func() (tfprotov6.ProviderServer, error) {
	return map[string]func() (tfprotov6.ProviderServer, error){
		"ai": providerserver.NewProtocol6WithError(New("acctest")()),
	}
}

func accCheckAllDestroyed(b *accBackend) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		if n := b.ItemCount(); n != 0 {
			return fmt.Errorf("expected 0 remaining items on backend after destroy, got %d", n)
		}
		return nil
	}
}

// TestAccResourceCRUDAndOwnership exercises Create, canonical Resource Identity,
// in-place Update, key-removal ownership relinquishment (0 agent calls + remote
// value preserved), immutable-field replacement, semantic Plan validation errors,
// and Destroy.
func TestAccResourceCRUDAndOwnership(t *testing.T) {
	h := newAccHarness(t)
	var beforeRelinquishCalls int

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. Create resource and verify properties, unmanaged output fields, and canonical identity.
			{
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name     = "payments"
    region   = "eastus"
    replicas = 2
    tags = {
      env  = "dev"
      team = "core"
    }
  }
}
`,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("id"), knownvalue.StringExact("/scopes/prod/app/payments")),
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("properties").AtMapKey("replicas"), knownvalue.Int64Exact(2)),
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("output").AtMapKey("serverNote"), knownvalue.StringExact("unmanaged-server-field")),
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("output").AtMapKey("etag"), knownvalue.StringExact("etag-1")),
					statecheck.ExpectIdentity("ai_resource.app", map[string]knownvalue.Check{
						"id":         knownvalue.StringExact("/scopes/prod/app/payments"),
						"kind":       knownvalue.StringExact("app"),
						"parent_id":  knownvalue.StringExact("/scopes/prod"),
						"attributes": knownvalue.Null(),
					}),
				},
			},
			// 2. In-place update (mutable field + nested tag).
			{
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name     = "payments"
    region   = "eastus"
    replicas = 4
    tags = {
      env  = "prod"
      team = "core"
    }
  }
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("ai_resource.app", plancheck.ResourceActionUpdate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("properties").AtMapKey("replicas"), knownvalue.Int64Exact(4)),
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("output").AtMapKey("etag"), knownvalue.StringExact("etag-2")),
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("output").AtMapKey("serverNote"), knownvalue.StringExact("unmanaged-server-field")),
				},
			},
			// 3. Relinquish ownership of `replicas` and `tags.team` -> 0 ApplyResourceChange calls, remote keeps values!
			{
				PreConfig: func() {
					beforeRelinquishCalls = h.countAgentCalls("ApplyResourceChange")
				},
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name   = "payments"
    region = "eastus"
    tags = {
      env = "prod"
    }
  }
}
`,
				Check: func(_ *terraform.State) error {
					if got := h.countAgentCalls("ApplyResourceChange"); got != beforeRelinquishCalls {
						return fmt.Errorf("expected 0 ApplyResourceChange calls on ownership relinquishment, got %d new calls", got-beforeRelinquishCalls)
					}
					item, ok := h.backend.GetItem("/scopes/prod/app/payments")
					if !ok {
						return fmt.Errorf("item missing on backend")
					}
					if intFromAny(item["replicas"]) != 4 {
						return fmt.Errorf("expected relinquished remote replicas=4 to remain untouched, got %v", item["replicas"])
					}
					return nil
				},
			},
			// 4. Semantic validation error during PlanResourceChange.
			{
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name     = "payments"
    region   = "eastus"
    replicas = -1
  }
}
`,
				ExpectError: regexp.MustCompile(`Invalid replicas`),
			},
			// 5. Immutable field change (`region`) forces destroy-and-recreate replacement.
			{
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name   = "payments"
    region = "westus"
    tags = {
      env = "prod"
    }
  }
}
`,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("ai_resource.app", plancheck.ResourceActionDestroyBeforeCreate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("properties").AtMapKey("region"), knownvalue.StringExact("westus")),
					statecheck.ExpectKnownValue("ai_resource.app", tfjsonpath.New("output").AtMapKey("etag"), knownvalue.StringExact("etag-1")),
				},
			},
		},
	})
}

// TestAccResourceDriftAndReconciliation exercises out-of-band mutation drift,
// out-of-band deletion drift, and delayed convergence triggering reconcileApply
// with explicit feedback.
func TestAccResourceDriftAndReconciliation(t *testing.T) {
	h := newAccHarness(t)

	cfg := h.providerBlock(false, false) + `
resource "ai_resource" "svc" {
  parent_id = "/scopes/prod"
  kind      = "service"
  properties = {
    name = "auth"
    tier = "standard"
  }
}
`

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. Create with delayed convergence: first PUT returns stale tier="basic",
			//    triggering reconcileApply with feedback which converges to "standard".
			{
				PreConfig: func() {
					h.backend.SetDelayedConvergence("/scopes/prod/service/auth", "tier", "basic", 1)
				},
				Config: cfg,
				Check: func(_ *terraform.State) error {
					sawFeedback := false
					for _, e := range h.agentCalls() {
						if e.Method == "ApplyResourceChange" && e.HasFeedback {
							sawFeedback = true
						}
					}
					if !sawFeedback {
						return fmt.Errorf("expected reconcileApply to invoke agent with feedback, calls=%+v", h.agentCalls())
					}
					return nil
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.svc", tfjsonpath.New("properties").AtMapKey("tier"), knownvalue.StringExact("standard")),
				},
			},
			// 2. Out-of-band drift on managed field -> detected and healed in-place.
			{
				PreConfig: func() {
					h.backend.MutateOutOfBand("/scopes/prod/service/auth", map[string]any{"tier": "drifted"})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("ai_resource.svc", plancheck.ResourceActionUpdate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.svc", tfjsonpath.New("properties").AtMapKey("tier"), knownvalue.StringExact("standard")),
				},
			},
			// 3. Out-of-band deletion -> detected and recreated.
			{
				PreConfig: func() {
					h.backend.DeleteOutOfBand("/scopes/prod/service/auth")
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("ai_resource.svc", plancheck.ResourceActionCreate),
					},
				},
			},
		},
	})
}

// TestAccResourceFlexibleProperties exercises opt-in flexible_properties mode:
// flat snake_case properties mapped to/from nested camelCase remote JSON,
// clean no-diff refresh (bypassing raw-output fast-path), update, and drift healing.
func TestAccResourceFlexibleProperties(t *testing.T) {
	h := newAccHarness(t)

	cfgV1 := h.providerBlock(true, true) + `
resource "ai_resource" "storage" {
  parent_id = "/scopes/prod"
  kind      = "storage"
  properties = {
    name            = "st01"
    min_tls_version = "TLS1_2"
    https_only      = true
    tier            = "Standard"
  }
}
`
	cfgV2 := h.providerBlock(true, true) + `
resource "ai_resource" "storage" {
  parent_id = "/scopes/prod"
  kind      = "storage"
  properties = {
    name            = "st01"
    min_tls_version = "TLS1_3"
    https_only      = true
    tier            = "Premium"
  }
}
`

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. Create + post-apply refresh must be completely clean even with fast_path=true.
			{
				Config: cfgV1,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("properties").AtMapKey("min_tls_version"), knownvalue.StringExact("TLS1_2")),
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("properties").AtMapKey("tier"), knownvalue.StringExact("Standard")),
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("output").AtMapKey("minimumTlsVersion"), knownvalue.StringExact("TLS1_2")),
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("output").AtMapKey("sku").AtMapKey("tier"), knownvalue.StringExact("Standard")),
				},
			},
			// 2. Explicit empty plan check.
			{
				Config: cfgV1,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectEmptyPlan(),
					},
				},
			},
			// 3. In-place update in flexible mode.
			{
				Config: cfgV2,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("properties").AtMapKey("min_tls_version"), knownvalue.StringExact("TLS1_3")),
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("properties").AtMapKey("tier"), knownvalue.StringExact("Premium")),
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("output").AtMapKey("minimumTlsVersion"), knownvalue.StringExact("TLS1_3")),
				},
			},
			// 4. A semantically equivalent value (letter case, for the mock agent)
			// plans the prior value, so there is no diff and state keeps "Premium".
			{
				Config: strings.Replace(cfgV2, `"Premium"`, `"premium"`, 1),
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("properties").AtMapKey("tier"), knownvalue.StringExact("Premium")),
				},
			},
			// 5. Out-of-band drift on camelCase remote field is detected and healed.
			{
				PreConfig: func() {
					h.backend.MutateOutOfBand("/scopes/prod/storage/st01", map[string]any{"minimumTlsVersion": "TLS1_0"})
				},
				Config: cfgV2,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("ai_resource.storage", plancheck.ResourceActionUpdate),
					},
				},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.storage", tfjsonpath.New("properties").AtMapKey("min_tls_version"), knownvalue.StringExact("TLS1_3")),
				},
			},
		},
	})
}

// TestAccResourceFastPathReadAndFallback exercises cached reads with zero agent
// calls, writes through the agent with the cached notes, and automatic
// fallback with fallback_error when a cached read fails.
func TestAccResourceFastPathReadAndFallback(t *testing.T) {
	h := newAccHarness(t)

	widgets := func(colorTwo string) string {
		cfg := h.providerBlock(true, false) + `
resource "ai_resource" "one" {
  parent_id = "/scopes/prod"
  kind      = "widget"
  properties = {
    name  = "w1"
    color = "blue"
  }
}
`
		if colorTwo != "" {
			cfg += fmt.Sprintf(`
resource "ai_resource" "two" {
  parent_id = "/scopes/prod"
  kind      = "widget"
  properties = {
    name  = "w2"
    color = %q
  }
}
`, colorTwo)
		}
		return cfg
	}
	// Reads of existing widgets hit the cache; each write goes to the agent
	// exactly once, with the notes learned from earlier calls.
	checkCalls := func(wantWrites int) resource.TestCheckFunc {
		return func(_ *terraform.State) error {
			writes := 0
			for _, e := range h.agentCalls() {
				switch e.Method {
				case "ReadResource":
					return fmt.Errorf("expected cached reads, got agent calls %+v", h.agentCalls())
				case "ApplyResourceChange":
					writes++
					if !e.HasNotes {
						return fmt.Errorf("expected cached notes in every agent write, got %+v", h.agentCalls())
					}
				}
			}
			if writes != wantWrites {
				return fmt.Errorf("expected %d agent writes, got %+v", wantWrites, h.agentCalls())
			}
			return nil
		}
	}

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. Cold create: learns read_command and notes.
			{Config: widgets("")},
			// 2. Refresh `one` from the cache; create `two` through the agent.
			{
				PreConfig: h.resetAgentLog,
				Config:    widgets("green"),
				Check:     checkCalls(1),
			},
			// 3. Updates go through the agent too.
			{
				PreConfig: h.resetAgentLog,
				Config:    widgets("yellow"),
				Check:     checkCalls(1),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.two", tfjsonpath.New("properties").AtMapKey("color"), knownvalue.StringExact("yellow")),
				},
			},
			// 4. Inject a one-shot 500 on GET -> fast-path read fails, falls back to agent with fallback_error, and succeeds!
			{
				PreConfig: func() {
					h.resetAgentLog()
					h.backend.FailNextRequest("GET", "/scopes/prod/widget/w1", 500)
				},
				Config: widgets("yellow"),
				Check: func(_ *terraform.State) error {
					sawFallback := false
					for _, e := range h.agentCalls() {
						if e.Method == "ReadResource" && e.HasFallback {
							sawFallback = true
						}
					}
					if !sawFallback {
						return fmt.Errorf("expected ReadResource fallback with fallback_error after injected 500, got %+v", h.agentCalls())
					}
					return nil
				},
			},
		},
	})
}

// TestAccResourceFastPathReadConfirmsDrift checks that drift observed by a
// cached read is confirmed by the agent: real drift is still planned, while
// an incomplete or stale cached read does not produce a false diff.
func TestAccResourceFastPathReadConfirmsDrift(t *testing.T) {
	h := newAccHarness(t)
	cfg := h.providerBlock(true, false) + `
resource "ai_resource" "d" {
  parent_id = "/scopes/prod"
  kind      = "drifty"
  properties = {
    name  = "d1"
    color = "blue"
  }
}
`
	const id = "/scopes/prod/drifty/d1"
	sawConfirmation := func(_ *terraform.State) error {
		for _, e := range h.agentCalls() {
			if e.Method == "ReadResource" && e.HasFallback {
				return nil
			}
		}
		return fmt.Errorf("expected the agent to confirm the drift seen by the cached read, got %+v", h.agentCalls())
	}

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. Create: learns read_command.
			{Config: cfg},
			// 2. Real drift: confirmed by the agent and healed.
			{
				PreConfig: func() {
					h.resetAgentLog()
					h.backend.MutateOutOfBand(id, map[string]any{"color": "red"})
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("ai_resource.d", plancheck.ResourceActionUpdate),
				}},
				Check: sawConfirmation,
			},
			// 3. False drift: the cached read returns a stale copy, but the
			//    agent's read matches the state, so there is no diff.
			{
				PreConfig: func() {
					h.resetAgentLog()
					h.backend.SeedItem("/scopes/prod", "drifty", "d1-stale", map[string]any{"color": "stale"})
					paths, _ := filepath.Glob(filepath.Join(os.Getenv(fastPathCacheEnv), "*", "drifty", "resource.json"))
					if len(paths) != 1 {
						t.Fatalf("expected one cache entry for kind drifty, got %v", paths)
					}
					raw, err := os.ReadFile(paths[0])
					if err != nil {
						t.Fatal(err)
					}
					var entry map[string]any
					if err := json.Unmarshal(raw, &entry); err != nil {
						t.Fatal(err)
					}
					entry["read_command"] = []string{h.agentPath, "--mock-http", "GET", "{{settings.base_url}}{{id}}-stale"}
					raw, _ = json.Marshal(entry)
					if err := os.WriteFile(paths[0], raw, 0o600); err != nil {
						t.Fatal(err)
					}
				},
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
				}},
				Check: func(st *terraform.State) error {
					h.backend.DeleteOutOfBand(id + "-stale")
					return sawConfirmation(st)
				},
			},
		},
	})
}

// TestAccSloppyAgentResponses runs a lifecycle with an agent that wraps
// every response in prose and a code fence and adds unknown keys, as models
// sometimes do. None of it may fail an operation.
func TestAccSloppyAgentResponses(t *testing.T) {
	h := newAccHarness(t)
	h.agentArgs = append(h.agentArgs, "--sloppy")
	cfg := func(color string) string {
		return h.providerBlock(true, false) + fmt.Sprintf(`
resource "ai_resource" "s" {
  parent_id = "/scopes/prod"
  kind      = "widget"
  properties = {
    name  = "s1"
    color = %q
  }
}

data "ai_resource" "s" {
  kind = "widget"
  id   = ai_resource.s.id
}
`, color)
	}
	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			{Config: cfg("blue")},
			{
				Config: cfg("green"),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.s", tfjsonpath.New("properties").AtMapKey("color"), knownvalue.StringExact("green")),
					statecheck.ExpectKnownValue("data.ai_resource.s", tfjsonpath.New("output").AtMapKey("color"), knownvalue.StringExact("green")),
				},
			},
		},
	})
}

// TestAccCreateRecordsIDOfRejectedResponse checks that a create whose
// response is rejected after the object was created does not orphan it: its
// ID is recorded as tainted, so the next apply replaces it instead of failing
// on the existing object.
func TestAccCreateRecordsIDOfRejectedResponse(t *testing.T) {
	h := newAccHarness(t)
	h.agentArgs = append(h.agentArgs, "--misspell-create-once", filepath.Join(t.TempDir(), "misspelled"))
	cfg := h.providerBlock(false, false) + `
resource "ai_resource" "r" {
  parent_id = "/scopes/prod"
  kind      = "widget"
  properties = {
    name  = "r1"
    color = "blue"
  }
}
`
	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			{
				Config:      cfg,
				ExpectError: regexp.MustCompile(`which looks like a misspelling of "diagnostics"`),
			},
			{
				Config: cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction("ai_resource.r", plancheck.ResourceActionReplace),
				}},
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.r", tfjsonpath.New("id"), knownvalue.StringExact("/scopes/prod/widget/r1")),
				},
			},
		},
	})
}

// TestAccDataSourcesSingularAndPlural exercises data.ai_resource (by ID, by unique
// query, 0-match error, >1-match ambiguity error) and data.ai_resources (N matches,
// 0-match empty array, fast-path read).
func TestAccDataSourcesSingularAndPlural(t *testing.T) {
	h := newAccHarness(t)
	idDB := h.backend.SeedItem("/scopes/prod", "app", "db-1", map[string]any{"role": "database"})
	h.backend.SeedItem("/scopes/prod", "app", "web-1", map[string]any{"role": "frontend"})
	h.backend.SeedItem("/scopes/prod", "app", "web-2", map[string]any{"role": "frontend"})

	validCfg := h.providerBlock(true, false) + fmt.Sprintf(`
data "ai_resource" "by_id" {
  kind = "app"
  id   = %q
}

data "ai_resource" "by_query" {
  parent_id = "/scopes/prod"
  kind      = "app"
  query = {
    role = "database"
  }
}

data "ai_resources" "webs" {
  parent_id = "/scopes/prod"
  kind      = "app"
  query = {
    prefix = "web-"
  }
}

data "ai_resources" "none" {
  parent_id = "/scopes/prod"
  kind      = "app"
  query = {
    prefix = "does-not-exist-"
  }
}
`, idDB)

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			// 1. Cold read of singular + plural data sources.
			{
				Config: validCfg,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("data.ai_resource.by_id", tfjsonpath.New("id"), knownvalue.StringExact(idDB)),
					statecheck.ExpectKnownValue("data.ai_resource.by_id", tfjsonpath.New("output").AtMapKey("role"), knownvalue.StringExact("database")),
					statecheck.ExpectKnownValue("data.ai_resource.by_query", tfjsonpath.New("id"), knownvalue.StringExact(idDB)),
					statecheck.ExpectKnownValue("data.ai_resources.webs", tfjsonpath.New("output"), knownvalue.ListSizeExact(2)),
					statecheck.ExpectKnownValue("data.ai_resources.none", tfjsonpath.New("output"), knownvalue.ListSizeExact(0)),
				},
			},
			// 2. Warm fast-path read for by_id and plural list data sources (only by_query has no single-object curl fast-path).
			{
				PreConfig: func() {
					h.resetAgentLog()
				},
				Config: h.providerBlock(true, false) + fmt.Sprintf(`
data "ai_resource" "by_id" {
  kind = "app"
  id   = %q
}

data "ai_resources" "webs" {
  parent_id = "/scopes/prod"
  kind      = "app"
  query = {
    prefix = "web-"
  }
}
`, idDB),
				Check: func(_ *terraform.State) error {
					if calls := h.agentCalls(); len(calls) != 0 {
						return fmt.Errorf("expected 0 agent calls on warm data source fast-path, got %+v", calls)
					}
					return nil
				},
			},
			// 3. Singular data source matching >1 objects errors.
			{
				Config: h.providerBlock(false, false) + `
data "ai_resource" "ambiguous" {
  parent_id = "/scopes/prod"
  kind      = "app"
  query = {
    prefix = "web-"
  }
}
`,
				ExpectError: regexp.MustCompile(`Ambiguous data source query`),
			},
			// 4. Singular data source matching 0 objects errors.
			{
				Config: h.providerBlock(false, false) + `
data "ai_resource" "missing" {
  parent_id = "/scopes/prod"
  kind      = "app"
  query = {
    prefix = "nope-"
  }
}
`,
				ExpectError: regexp.MustCompile(`No matching object`),
			},
		},
	})
}

// TestAccResourceImportByIDAndIdentity exercises importing existing resources
// via deterministic ID string, via identity with arbitrary key-value attributes,
// via canonical identity (ImportBlockWithResourceIdentity), and ambiguity errors
// in both modes.
func TestAccResourceImportByIDAndIdentity(t *testing.T) {
	h := newAccHarness(t)
	idAlpha := h.backend.SeedItem("/scopes/prod", "app", "alpha", map[string]any{"env": "prod", "tier": "gold"})
	h.backend.SeedItem("/scopes/prod", "app", "shared", map[string]any{"env": "prod", "tier": "gold"})
	idSharedStaging := h.backend.SeedItem("/scopes/staging", "app", "shared", map[string]any{"env": "staging", "tier": "silver"})

	importedCfg := h.providerBlock(true, false) + `
resource "ai_resource" "alpha" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name = "alpha"
    env  = "prod"
  }
}

resource "ai_resource" "shared_staging" {
  parent_id = "/scopes/staging"
  kind      = "app"
  properties = {
    name = "shared"
    env  = "staging"
  }
}
`

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_12_0),
		},
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			// 1. Import by deterministic ID string + import by identity with arbitrary KVs.
			{
				Config: importedCfg + fmt.Sprintf(`
import {
  to = ai_resource.alpha
  id = %q
}

import {
  to = ai_resource.shared_staging
  identity = {
    kind       = "app"
    attributes = ["name=shared", "env=staging"]
  }
}
`, idAlpha),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.alpha", tfjsonpath.New("id"), knownvalue.StringExact(idAlpha)),
					statecheck.ExpectKnownValue("ai_resource.alpha", tfjsonpath.New("properties").AtMapKey("env"), knownvalue.StringExact("prod")),
					statecheck.ExpectIdentity("ai_resource.alpha", map[string]knownvalue.Check{
						"id":         knownvalue.StringExact(idAlpha),
						"kind":       knownvalue.StringExact("app"),
						"parent_id":  knownvalue.StringExact("/scopes/prod"),
						"attributes": knownvalue.Null(),
					}),
					statecheck.ExpectKnownValue("ai_resource.shared_staging", tfjsonpath.New("id"), knownvalue.StringExact(idSharedStaging)),
					statecheck.ExpectKnownValue("ai_resource.shared_staging", tfjsonpath.New("properties").AtMapKey("env"), knownvalue.StringExact("staging")),
					statecheck.ExpectIdentity("ai_resource.shared_staging", map[string]knownvalue.Check{
						"id":         knownvalue.StringExact(idSharedStaging),
						"kind":       knownvalue.StringExact("app"),
						"parent_id":  knownvalue.StringExact("/scopes/staging"),
						"attributes": knownvalue.Null(),
					}),
				},
			},
			// 2. Subsequent plan after import is completely empty.
			{
				Config: importedCfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectEmptyPlan(),
					},
				},
			},
			// 3. Framework ImportBlockWithResourceIdentity round-trip using stored canonical identity
			//    (also exercises fast-path read_command reuse with fast_path = true).
			{
				PreConfig: func() {
					h.resetAgentLog()
				},
				ResourceName:       "ai_resource.alpha",
				ImportState:        true,
				ImportStateKind:    resource.ImportBlockWithResourceIdentity,
				ExpectNonEmptyPlan: true,
				ImportPlanChecks: resource.ImportPlanChecks{
					PreApply: []plancheck.PlanCheck{
						plancheck.ExpectResourceAction("ai_resource.alpha", plancheck.ResourceActionUpdate),
					},
				},
			},
			// 4. Ambiguous import by ID string errors.
			{
				Config: importedCfg + `
import {
  to = ai_resource.dup_by_id
  id = "shared"
}

resource "ai_resource" "dup_by_id" {
  kind = "app"
  properties = { name = "shared" }
}
`,
				ExpectError: regexp.MustCompile(`Ambiguous import ID`),
			},
			// 5. Ambiguous import by identity (matches 2 across prod & staging) errors.
			{
				Config: importedCfg + `
import {
  to = ai_resource.dup_by_ident
  identity = {
    kind       = "app"
    attributes = ["name=shared"]
  }
}

resource "ai_resource" "dup_by_ident" {
  kind = "app"
  properties = { name = "shared" }
}
`,
				ExpectError: regexp.MustCompile(`Ambiguous import identity`),
			},
		},
	})
}

// TestAccActionTriggerAndNotes exercises Terraform 1.14+ action "ai_action"
// via lifecycle action_trigger (after_create + after_update), reuse of the
// learned fast-path notes, and error diagnostic propagation.
func TestAccActionTriggerAndNotes(t *testing.T) {
	h := newAccHarness(t)

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_14_0),
		},
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. ValidateActionConfig rejects blank action name.
			{
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name    = "checkout"
    version = "v1"
  }
  lifecycle {
    action_trigger {
      events  = [after_create]
      actions = [action.ai_action.blank]
    }
  }
}

action "ai_action" "blank" {
  config {
    action = "   "
  }
}
`,
				ExpectError: regexp.MustCompile(`action must be a non-empty string`),
			},
			// 2. Create resource -> triggers after_create action via agent and learns notes.
			{
				Config: h.providerBlock(true, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name    = "checkout"
    version = "v1"
  }
  lifecycle {
    action_trigger {
      events  = [after_create, after_update]
      actions = [action.ai_action.notify]
    }
  }
}

action "ai_action" "notify" {
  config {
    target_id = ai_resource.app.id
    kind      = "app"
    action    = "notify"
    parameters = {
      channel = "ops"
    }
  }
}
`,
				Check: func(_ *terraform.State) error {
					calls := h.backend.ActionCalls()
					if len(calls) != 1 {
						return fmt.Errorf("expected 1 action call on after_create, got %+v", calls)
					}
					if calls[0].Action != "notify" || calls[0].TargetID != "/scopes/prod/app/checkout" || calls[0].Parameters["channel"] != "ops" {
						return fmt.Errorf("unexpected action call payload: %+v", calls[0])
					}
					return nil
				},
			},
			// 3. Update resource -> triggers after_update action via the agent, which receives the learned notes.
			{
				PreConfig: func() {
					h.resetAgentLog()
				},
				Config: h.providerBlock(true, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name    = "checkout"
    version = "v2"
  }
  lifecycle {
    action_trigger {
      events  = [after_create, after_update]
      actions = [action.ai_action.notify]
    }
  }
}

action "ai_action" "notify" {
  config {
    target_id = ai_resource.app.id
    kind      = "app"
    action    = "notify"
    parameters = {
      channel = "ops"
    }
  }
}
`,
				Check: func(_ *terraform.State) error {
					calls := h.backend.ActionCalls()
					if len(calls) != 2 {
						return fmt.Errorf("expected 2 total action calls after update, got %+v", calls)
					}
					for _, e := range h.agentCalls() {
						if e.Method == "InvokeAction" && e.HasNotes {
							return nil
						}
					}
					return fmt.Errorf("expected an agent InvokeAction call with cached notes, got %+v", h.agentCalls())
				},
			},
			// 4. Action failure surfaces as ERROR diagnostic.
			{
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = {
    name    = "checkout"
    version = "v3"
  }
  lifecycle {
    action_trigger {
      events  = [after_update]
      actions = [action.ai_action.bad]
    }
  }
}

action "ai_action" "bad" {
  config {
    target_id = ai_resource.app.id
    kind      = "app"
    action    = "fail"
  }
}
`,
				ExpectError: regexp.MustCompile(`Action 'fail' failed`),
			},
		},
	})
}

// TestAccResourceTimeouts exercises the standard `timeouts` attribute: invalid
// durations are rejected at validate time, an operation exceeding its
// configured timeout terminates the agent with a clear error (and leaves no
// orphaned remote object), and valid timeouts round-trip through state.
func TestAccResourceTimeouts(t *testing.T) {
	h := newAccHarness(t)
	var start time.Time

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. Invalid duration is rejected before any agent call.
			{
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "svc" {
  parent_id = "/scopes/prod"
  kind      = "svc"
  properties = { name = "slow" }
  timeouts = {
    create = "not-a-duration"
  }
}
`,
				ExpectError: regexp.MustCompile(`Invalid Attribute Value Time Duration`),
			},
			// 2. The backend stalls the create far beyond timeouts.create: the agent
			//    is terminated at the deadline with a clear error instead of hanging.
			{
				PreConfig: func() {
					h.backend.DelayNextRequest("PUT", "/scopes/prod/svc/slow", time.Minute)
					start = time.Now()
				},
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "svc" {
  parent_id = "/scopes/prod"
  kind      = "svc"
  properties = { name = "slow" }
  timeouts = {
    create = "2s"
  }
}
`,
				ExpectError: regexp.MustCompile(`timed out during\s+ApplyResourceChange`),
			},
			// 3. The timed-out create left nothing behind, and valid timeouts are
			//    accepted and stored in state.
			{
				PreConfig: func() {
					if elapsed := time.Since(start); elapsed > 30*time.Second {
						t.Fatalf("timed-out create took %s; expected termination near the 2s deadline", elapsed)
					}
					if n := h.backend.ItemCount(); n != 0 {
						t.Fatalf("expected no orphaned object after timed-out create, got %d", n)
					}
				},
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "svc" {
  parent_id = "/scopes/prod"
  kind      = "svc"
  properties = { name = "ok" }
  timeouts = {
    create = "45m"
    read   = "1m"
  }
}
`,
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("ai_resource.svc", tfjsonpath.New("timeouts").AtMapKey("create"), knownvalue.StringExact("45m")),
					statecheck.ExpectKnownValue("ai_resource.svc", tfjsonpath.New("timeouts").AtMapKey("read"), knownvalue.StringExact("1m")),
					statecheck.ExpectKnownValue("ai_resource.svc", tfjsonpath.New("id"), knownvalue.StringExact("/scopes/prod/svc/ok")),
				},
			},
		},
	})
}

// TestAccDataSourceTimeout: a data source read exceeding `timeouts = { read = ... }`
// terminates the agent with a clear error.
func TestAccDataSourceTimeout(t *testing.T) {
	h := newAccHarness(t)
	id := h.backend.SeedItem("/scopes/prod", "app", "slow-db", map[string]any{"role": "database"})
	var start time.Time

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					h.backend.DelayNextRequest("GET", id, time.Minute)
					start = time.Now()
				},
				Config: h.providerBlock(false, false) + fmt.Sprintf(`
data "ai_resource" "slow" {
  kind = "app"
  id   = %q
  timeouts = {
    read = "2s"
  }
}
`, id),
				ExpectError: regexp.MustCompile(`timed out during\s+ReadDataSource`),
			},
			{
				PreConfig: func() {
					if elapsed := time.Since(start); elapsed > 30*time.Second {
						t.Fatalf("timed-out data source read took %s; expected termination near the 2s deadline", elapsed)
					}
				},
				Config: h.providerBlock(false, false) + fmt.Sprintf(`
data "ai_resource" "slow" {
  kind = "app"
  id   = %q
  timeouts = {
    read = "1m"
  }
}
`, id),
				ConfigStateChecks: []statecheck.StateCheck{
					statecheck.ExpectKnownValue("data.ai_resource.slow", tfjsonpath.New("output").AtMapKey("role"), knownvalue.StringExact("database")),
				},
			},
		},
	})
}

// TestAccActionTimeout: an action exceeding `timeouts = { invoke = ... }` terminates
// the agent with a clear error.
func TestAccActionTimeout(t *testing.T) {
	h := newAccHarness(t)

	resource.ParallelTest(t, resource.TestCase{
		TerraformVersionChecks: []tfversion.TerraformVersionCheck{
			tfversion.SkipBelow(tfversion.Version1_14_0),
		},
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					h.backend.DelayNextRequest("POST", "/scopes/prod/app/slow/actions/notify", time.Minute)
				},
				Config: h.providerBlock(false, false) + `
resource "ai_resource" "app" {
  parent_id = "/scopes/prod"
  kind      = "app"
  properties = { name = "slow" }
  lifecycle {
    action_trigger {
      events  = [after_create]
      actions = [action.ai_action.notify]
    }
  }
}

action "ai_action" "notify" {
  config {
    target_id = ai_resource.app.id
    kind      = "app"
    action    = "notify"
    timeouts = {
      invoke = "2s"
    }
  }
}
`,
				ExpectError: regexp.MustCompile(`timed out during\s+InvokeAction`),
			},
		},
	})
}

// TestAccFastPathHonorsOperationTimeout: a cached fast-path command is bounded
// by the operation timeout (here `timeouts = { read = "2s" }`) rather than a
// fixed internal cap.
func TestAccFastPathHonorsOperationTimeout(t *testing.T) {
	h := newAccHarness(t)
	var start time.Time

	cfg := h.providerBlock(true, false) + `
resource "ai_resource" "svc" {
  parent_id = "/scopes/prod"
  kind      = "svc"
  properties = { name = "fp" }
  timeouts = {
    read = "2s"
  }
}
`

	resource.ParallelTest(t, resource.TestCase{
		ProtoV6ProviderFactories: accProtoV6ProviderFactories(),
		CheckDestroy:             accCheckAllDestroyed(h.backend),
		Steps: []resource.TestStep{
			// 1. Create learns the read_command fast path.
			{Config: cfg},
			// 2. The cached read_command stalls: it must stop at the 2s read
			//    timeout (well before the mock HTTP client's own 10s timeout).
			{
				PreConfig: func() {
					h.resetAgentLog()
					h.backend.DelayNextRequest("GET", "/scopes/prod/svc/fp", time.Minute)
					start = time.Now()
				},
				Config:      cfg,
				ExpectError: regexp.MustCompile(`timed out`),
			},
			// 3. Verify timing; the resource is healthy again afterwards.
			{
				PreConfig: func() {
					if elapsed := time.Since(start); elapsed > 8*time.Second {
						t.Fatalf("fast-path read took %s; expected it bounded by the 2s read timeout", elapsed)
					}
				},
				Config: cfg,
			},
		},
	})
}
