package provider

import "testing"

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
