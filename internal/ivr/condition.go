package ivr

import (
	"math"
	"strconv"
	"strings"
)

// conditionLabels maps a rule's op to the words the editor shows for it, so a
// call's trace reads the way the flow was written.
var conditionLabels = map[string]string{
	"eq":  "equals",
	"ne":  "not equals",
	"gt":  "greater than",
	"lt":  "less than",
	"gte": "greater than or equal to",
	"lte": "less than or equal to",
}

// EvalCondition decides a Condition node's branch: "rule:<id>" for the first
// rule that holds for the node's variable, else "default" (the editor's
// "Otherwise"). The node's config is {variable, rules: [{id, op, value}]}.
//
// Call variables are all text (an http_callback's 45 is stored as "45"), so
// eq/ne compare text, ignoring case and surrounding spaces, while gt/lt/gte/lte
// read both sides as numbers and are false when either side isn't one. A rule's
// value may hold {{vars}}.
//
// What the call doesn't know never picks a rule: a variable the call never set
// (the lookup that should have filled it failed) takes "default" whatever the
// rules say, and so does a rule whose value still holds an unresolved {{var}}.
// Otherwise "not equals" would be true for every caller during a CRM outage.
// A variable that is set but empty is compared like any other text.
//
// A flow written through the API can carry anything: a rule that isn't an
// object, has no id or an unknown op is skipped rather than failing the call.
//
// detail is the trace line. It shows the rule as configured, never the
// variable's live value, so a caller's data doesn't land in the call log.
// Shared by the live driver and the simulator so the two agree.
func EvalCondition(config map[string]interface{}, vars map[string]string) (outcome, detail string) {
	// The editor's other fields take {{name}}; accept it here too.
	name := strings.TrimSpace(StringFromConfig(config, "variable"))
	name = strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(name, "{{"), "}}"))
	otherwise := name + ": otherwise"
	if name == "" {
		return "default", otherwise
	}
	left, set := vars[name]
	if !set {
		return "default", otherwise
	}
	list, _ := config["rules"].([]interface{})
	for _, raw := range list {
		r, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		// A value written through the API as a JSON number (18, not "18") is
		// still the value the author meant.
		id, op, value := StringFromConfig(r, "id"), StringFromConfig(r, "op"), StringifyJSON(r["value"])
		label, known := conditionLabels[op]
		if id == "" || !known {
			continue
		}
		right := SubstituteVars(value, vars)
		if strings.Contains(value, "{{") && strings.Contains(right, "{{") {
			continue // compares against a variable the call never set
		}
		if conditionHolds(op, left, right) {
			return "rule:" + id, name + " " + label + " " + value
		}
	}
	return "default", otherwise
}

// conditionHolds applies one known op to the variable's value and the rule's.
func conditionHolds(op, left, right string) bool {
	switch op {
	case "eq", "ne":
		same := strings.EqualFold(strings.TrimSpace(left), strings.TrimSpace(right))
		return same == (op == "eq")
	}
	l, lok := conditionNumber(left)
	r, rok := conditionNumber(right)
	if !lok || !rok {
		return false
	}
	switch op {
	case "gt":
		return l > r
	case "lt":
		return l < r
	case "gte":
		return l >= r
	default: // lte
		return l <= r
	}
}

// conditionNumber reads s as a plain decimal number. ParseFloat also accepts
// "NaN", "Infinity" and hex floats, none of which a flow author means by a
// number, and each would make an ordering compare surprising.
func conditionNumber(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if strings.ContainsAny(s, "xX_") {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// ConditionOutcome resolves the outcome a Condition node takes. A rule that
// holds but has no edge wired (a half-built flow) takes "default" when that is
// wired, instead of ending the call. Shared by Walk and the simulator's
// interactive session so the two agree.
func ConditionOutcome(flow *Flow, nodeID, outcome string) string {
	if strings.HasPrefix(outcome, "rule:") && FindNextNode(flow, nodeID, outcome) == "" && FindNextNode(flow, nodeID, "default") != "" {
		return "default"
	}
	return outcome
}
