package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func TestActionInputsReferenced(t *testing.T) {
	if !actionInputsReferenced([]string{"tool", "run"}, false, nil) {
		t.Fatal("expected parameterless action without target_id to pass")
	}
	if actionInputsReferenced([]string{"tool", "run"}, true, nil) {
		t.Fatal("expected missing {{target_id}} to fail when target_id is configured")
	}
	if !actionInputsReferenced([]string{"tool", "run", "{{target_id}}"}, true, nil) {
		t.Fatal("expected {{target_id}} reference to pass")
	}
	if actionInputsReferenced([]string{"tool", "run", "{{target_id}}", "{{parameters.a}}"}, true, []byte(`{"a":1,"b":2}`)) {
		t.Fatal("expected missing parameter leaf {{parameters.b}} to fail")
	}
	if !actionInputsReferenced([]string{"tool", "run", "{{target_id}}", "{{parameters.a}}", "{{parameters.b}}"}, true, []byte(`{"a":1,"b":2}`)) {
		t.Fatal("expected all parameter leaves referenced to pass")
	}
	if !actionInputsReferenced([]string{"tool", "run", "{{target_id}}", "--body", "{{parameters_json}}"}, true, []byte(`{"a":1,"b":2}`)) {
		t.Fatal("expected {{parameters_json}} to cover all parameter leaves")
	}
}

func TestProtocol6ActionInvokeAndFastPath(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	t.Setenv("TF_AI_CACHE_DIR", filepath.Join(tmp, "cache"))

	callsFile := filepath.Join(tmp, "calls.txt")
	fastLogFile := filepath.Join(tmp, "fast.txt")
	t.Setenv("CALLS_FILE", callsFile)
	t.Setenv("FAST_LOG_FILE", fastLogFile)

	fastTool := filepath.Join(tmp, "fast-action")
	fastBody := `#!/usr/bin/env python3
import os, sys
if sys.argv[1] == "fail":
    sys.exit(1)
with open(os.environ["FAST_LOG_FILE"], "a") as f:
    f.write(" ".join(sys.argv[1:]) + "\n")
print("fast-ran:" + sys.argv[1] + ":" + sys.argv[2])
`
	if err := os.WriteFile(fastTool, []byte(fastBody), 0o700); err != nil {
		t.Fatal(err)
	}

	agentScript := filepath.Join(tmp, "action-agent")
	agentBody := `#!/usr/bin/env python3
import json, os, sys
raw = sys.stdin.read()
env = json.loads(raw.split("\nInput:\n", 1)[1])
with open(os.environ["CALLS_FILE"], "a") as f:
    f.write(env["method"] + ":" + str(bool((env.get("fast_path_context") or {}).get("fallback_error"))) + "\n")
cfg = env["request"]["config"]
if cfg["action"] == "boom":
    print(json.dumps({
        "diagnostics": [{"severity": "ERROR", "summary": "Action failed", "detail": "remote rejected"}]
    }))
    sys.exit(0)
print(json.dumps({
    "message": "Restarted " + (cfg.get("target_id") or ""),
    "output": {"status": "ok"},
    "fast_path": {
        "invoke_command": [os.environ["FAST_TOOL"], "{{target_id}}", "{{parameters.mode}}"],
        "notes": "fast-action tool"
    },
    "diagnostics": []
}))
`
	if err := os.WriteFile(agentScript, []byte(agentBody), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAST_TOOL", fastTool)

	srv := providerserver.NewProtocol6(New("test")())()
	actionSrv, ok := srv.(tfprotov6.ActionServer)
	if !ok {
		t.Fatal("expected provider server to implement tfprotov6.ActionServer")
	}

	// Verify GetMetadata lists ai_action.
	metaResp, err := srv.GetMetadata(ctx, &tfprotov6.GetMetadataRequest{})
	if err != nil {
		t.Fatal(err)
	}
	foundAction := false
	for _, a := range metaResp.Actions {
		if a.TypeName == "ai_action" {
			foundAction = true
		}
	}
	if !foundAction {
		t.Fatalf("expected ai_action in GetMetadata.Actions, got %+v", metaResp.Actions)
	}

	// Configure provider with fast_path = true.
	providerType := tftypes.Object{
		AttributeTypes: map[string]tftypes.Type{
			"settings":            tftypes.DynamicPseudoType,
			"prompt":              tftypes.String,
			"fast_path":           tftypes.Bool,
			"flexible_properties": tftypes.Bool,
			"agent": tftypes.Object{
				AttributeTypes: map[string]tftypes.Type{
					"path": tftypes.String,
					"args": tftypes.List{ElementType: tftypes.String},
				},
			},
		},
	}
	pVal := tftypes.NewValue(providerType, map[string]tftypes.Value{
		"settings":            tftypes.NewValue(tftypes.DynamicPseudoType, nil),
		"prompt":              tftypes.NewValue(tftypes.String, nil),
		"fast_path":           tftypes.NewValue(tftypes.Bool, true),
		"flexible_properties": tftypes.NewValue(tftypes.Bool, nil),
		"agent": tftypes.NewValue(providerType.AttributeTypes["agent"], map[string]tftypes.Value{
			"path": tftypes.NewValue(tftypes.String, agentScript),
			"args": tftypes.NewValue(tftypes.List{ElementType: tftypes.String}, nil),
		}),
	})
	pDV, err := tfprotov6.NewDynamicValue(providerType, pVal)
	if err != nil {
		t.Fatal(err)
	}
	cfgResp, err := srv.ConfigureProvider(ctx, &tfprotov6.ConfigureProviderRequest{Config: &pDV})
	if err != nil || len(cfgResp.Diagnostics) > 0 {
		t.Fatalf("ConfigureProvider failed: err=%v diags=%v", err, cfgResp.Diagnostics)
	}

	actionType := aiActionSchema().Type().TerraformType(ctx)
	makeActionDV := func(act, target, mode string) *tfprotov6.DynamicValue {
		paramType := tftypes.Object{AttributeTypes: map[string]tftypes.Type{"mode": tftypes.String}}
		paramVal := tftypes.NewValue(paramType, map[string]tftypes.Value{
			"mode": tftypes.NewValue(tftypes.String, mode),
		})
		v := tftypes.NewValue(actionType, map[string]tftypes.Value{
			"action":     tftypes.NewValue(tftypes.String, act),
			"target_id":  tftypes.NewValue(tftypes.String, target),
			"kind":       tftypes.NewValue(tftypes.String, "demo/vm"),
			"parameters": paramVal,
			"prompt":     tftypes.NewValue(tftypes.String, nil),
			"fast_path":  tftypes.NewValue(tftypes.Bool, nil),
		})
		dv, err := tfprotov6.NewDynamicValue(actionType, v)
		if err != nil {
			t.Fatal(err)
		}
		return &dv
	}

	// 1. ValidateActionConfig rejects blank action.
	badVal := tftypes.NewValue(actionType, map[string]tftypes.Value{
		"action":     tftypes.NewValue(tftypes.String, "   "),
		"target_id":  tftypes.NewValue(tftypes.String, nil),
		"kind":       tftypes.NewValue(tftypes.String, nil),
		"parameters": tftypes.NewValue(tftypes.DynamicPseudoType, nil),
		"prompt":     tftypes.NewValue(tftypes.String, nil),
		"fast_path":  tftypes.NewValue(tftypes.Bool, nil),
	})
	badDV, _ := tfprotov6.NewDynamicValue(actionType, badVal)
	valResp, err := actionSrv.ValidateActionConfig(ctx, &tfprotov6.ValidateActionConfigRequest{
		ActionType: "ai_action",
		Config:     &badDV,
	})
	if err != nil || len(valResp.Diagnostics) == 0 {
		t.Fatalf("expected validation error for blank action, got err=%v diags=%v", err, valResp.Diagnostics)
	}

	// 2. PlanAction succeeds with 0 agent calls.
	planResp, err := actionSrv.PlanAction(ctx, &tfprotov6.PlanActionRequest{
		ActionType: "ai_action",
		Config:     makeActionDV("restart", "/vm/1", "graceful"),
	})
	if err != nil || len(planResp.Diagnostics) > 0 {
		t.Fatalf("PlanAction failed: err=%v diags=%v", err, planResp.Diagnostics)
	}
	if _, err := os.Stat(callsFile); !os.IsNotExist(err) {
		t.Fatal("expected PlanAction to make 0 agent calls")
	}

	collectStream := func(dv *tfprotov6.DynamicValue) ([]string, []*tfprotov6.Diagnostic) {
		stream, err := actionSrv.InvokeAction(ctx, &tfprotov6.InvokeActionRequest{
			ActionType: "ai_action",
			Config:     dv,
		})
		if err != nil {
			t.Fatal(err)
		}
		var msgs []string
		var diags []*tfprotov6.Diagnostic
		for ev := range stream.Events {
			switch e := ev.Type.(type) {
			case tfprotov6.ProgressInvokeActionEventType:
				msgs = append(msgs, e.Message)
			case tfprotov6.CompletedInvokeActionEventType:
				diags = append(diags, e.Diagnostics...)
			}
		}
		return msgs, diags
	}

	// 3. First InvokeAction calls agent and caches invoke_command.
	msgs, diags := collectStream(makeActionDV("restart", "/vm/1", "graceful"))
	if len(diags) > 0 {
		t.Fatalf("unexpected diagnostics: %+v", diags)
	}
	if !strings.Contains(strings.Join(msgs, "\n"), "Restarted /vm/1") {
		t.Fatalf("expected progress message from agent, got %v", msgs)
	}

	// 4. Second InvokeAction hits fast-path invoke_command (0 agent calls).
	msgs2, diags2 := collectStream(makeActionDV("restart", "/vm/2", "force"))
	if len(diags2) > 0 {
		t.Fatalf("unexpected fast-path diagnostics: %+v", diags2)
	}
	if !strings.Contains(strings.Join(msgs2, "\n"), "fast-ran:/vm/2:force") {
		t.Fatalf("expected fast-path stdout progress, got %v", msgs2)
	}
	callsAfterFast, _ := os.ReadFile(callsFile)
	if strings.TrimSpace(string(callsAfterFast)) != "InvokeAction:False" {
		t.Fatalf("expected 1 total agent call after fast-path hit, got %q", string(callsAfterFast))
	}

	// 5. Failing fast-path command falls back to agent with fallback_error.
	_, diags3 := collectStream(makeActionDV("restart", "fail", "force"))
	if len(diags3) > 0 {
		t.Fatalf("expected fallback to succeed, got %+v", diags3)
	}
	callsAfterFallback, _ := os.ReadFile(callsFile)
	if !strings.Contains(string(callsAfterFallback), "InvokeAction:True") {
		t.Fatalf("expected fallback_error on retry, got %q", string(callsAfterFallback))
	}

	// 6. Agent error diagnostic propagates cleanly.
	_, errDiags := collectStream(makeActionDV("boom", "/vm/1", "graceful"))
	if len(errDiags) == 0 || errDiags[0].Severity != tfprotov6.DiagnosticSeverityError {
		t.Fatalf("expected ERROR diagnostic on failing action, got %+v", errDiags)
	}
}
