package ivr_test

import (
	"testing"

	"github.com/shridarpatil/tring/internal/ivr"
)

func rule(id, op, value string) map[string]interface{} {
	return map[string]interface{}{"id": id, "op": op, "value": value}
}

func rules(rs ...map[string]interface{}) []interface{} {
	out := make([]interface{}, len(rs))
	for i, r := range rs {
		out[i] = r
	}
	return out
}

func TestEvalCondition(t *testing.T) {
	langRules := rules(rule("a", "eq", "en"), rule("b", "eq", "hi"))
	tests := []struct {
		name        string
		variable    string
		rules       interface{}
		vars        map[string]string
		wantOutcome string
		wantDetail  string
	}{
		{"first true rule wins", "lang", langRules, map[string]string{"lang": "hi"}, "rule:b", "lang equals hi"},
		{"no rule true", "lang", langRules, map[string]string{"lang": "kn"}, "default", "lang: otherwise"},
		{"eq ignores case and spaces", "lang", langRules, map[string]string{"lang": " Hi "}, "rule:b", "lang equals hi"},
		{"missing variable, eq", "lang", rules(rule("a", "eq", "en")), nil, "default", "lang: otherwise"},
		// A lookup that failed must not route callers: a "not equals" rule
		// would otherwise be true for everyone whenever the CRM is down.
		{"missing variable, ne", "lang", rules(rule("a", "ne", "en")), nil, "default", "lang: otherwise"},
		{"missing variable, eq blank", "lang", rules(rule("a", "eq", "")), nil, "default", "lang: otherwise"},
		{"empty variable, eq blank", "lang", rules(rule("a", "eq", "")), map[string]string{"lang": ""}, "rule:a", "lang equals "},
		{"empty variable, ne", "lang", rules(rule("a", "ne", "en")), map[string]string{"lang": ""}, "rule:a", "lang not equals en"},
		{"unresolved value, ne", "lang", rules(rule("a", "ne", "{{missing}}")), map[string]string{"lang": "en"}, "default", "lang: otherwise"},
		{"number written as a JSON number, eq", "tier", []interface{}{map[string]interface{}{"id": "a", "op": "eq", "value": float64(1)}}, map[string]string{"tier": "1"}, "rule:a", "tier equals 1"},
		{"number written as a JSON number, gt", "age", []interface{}{map[string]interface{}{"id": "a", "op": "gt", "value": float64(18)}}, map[string]string{"age": "21"}, "rule:a", "age greater than 18"},
		{"JSON number value, variable unset", "tier", []interface{}{map[string]interface{}{"id": "a", "op": "eq", "value": float64(1)}}, nil, "default", "tier: otherwise"},
		{"braced variable name", "{{lang}}", langRules, map[string]string{"lang": "en"}, "rule:a", "lang equals en"},

		{"gt as numbers, not text", "bal", rules(rule("a", "gt", "9")), map[string]string{"bal": "10"}, "rule:a", "bal greater than 9"},
		{"lt false", "bal", rules(rule("a", "lt", "9")), map[string]string{"bal": "10"}, "default", "bal: otherwise"},
		{"lt true with decimals", "bal", rules(rule("a", "lt", "9.5")), map[string]string{"bal": "-2.25"}, "rule:a", "bal less than 9.5"},
		{"gte equal", "bal", rules(rule("a", "gte", "10")), map[string]string{"bal": "10"}, "rule:a", "bal greater than or equal to 10"},
		{"lte equal", "bal", rules(rule("a", "lte", "10")), map[string]string{"bal": "10"}, "rule:a", "bal less than or equal to 10"},
		{"gt equal is false", "bal", rules(rule("a", "gt", "10")), map[string]string{"bal": "10"}, "default", "bal: otherwise"},
		{"numeric op on text", "bal", rules(rule("a", "gt", "1")), map[string]string{"bal": "abc"}, "default", "bal: otherwise"},
		{"numeric op, text value", "bal", rules(rule("a", "gt", "abc")), map[string]string{"bal": "5"}, "default", "bal: otherwise"},
		{"numeric op on NaN", "bal", rules(rule("a", "gt", "1")), map[string]string{"bal": "NaN"}, "default", "bal: otherwise"},
		{"numeric op on Infinity", "bal", rules(rule("a", "gt", "1")), map[string]string{"bal": "Infinity"}, "default", "bal: otherwise"},
		{"numeric op on hex", "bal", rules(rule("a", "gt", "1")), map[string]string{"bal": "0x10"}, "default", "bal: otherwise"},
		{"numeric op on missing variable", "bal", rules(rule("a", "lt", "1")), nil, "default", "bal: otherwise"},

		{"value from a variable", "bal", rules(rule("a", "gt", "{{limit}}")), map[string]string{"bal": "5", "limit": "3"}, "rule:a", "bal greater than {{limit}}"},
		{"unresolved value", "lang", rules(rule("a", "eq", "{{missing}}")), map[string]string{"lang": "en"}, "default", "lang: otherwise"},

		{"unknown op is skipped", "lang", rules(rule("a", "contains", "en"), rule("b", "eq", "en")), map[string]string{"lang": "en"}, "rule:b", "lang equals en"},
		{"rule with no id is skipped", "lang", rules(rule("", "eq", "en")), map[string]string{"lang": "en"}, "default", "lang: otherwise"},
		{"rules is not a list", "lang", "nope", map[string]string{"lang": "en"}, "default", "lang: otherwise"},
		{"rule is not an object", "lang", []interface{}{"x", float64(3), nil, rule("b", "eq", "en")}, map[string]string{"lang": "en"}, "rule:b", "lang equals en"},
		{"empty variable", "", langRules, map[string]string{"lang": "en"}, "default", ": otherwise"},
		{"duplicate ids, first wins", "lang", rules(rule("a", "eq", "en"), rule("a", "ne", "zz")), map[string]string{"lang": "en"}, "rule:a", "lang equals en"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := map[string]interface{}{"variable": tt.variable, "rules": tt.rules}
			outcome, detail := ivr.EvalCondition(cfg, tt.vars)
			if outcome != tt.wantOutcome || detail != tt.wantDetail {
				t.Fatalf("EvalCondition = (%q, %q), want (%q, %q)", outcome, detail, tt.wantOutcome, tt.wantDetail)
			}
		})
	}
}

func TestEvalConditionNilConfig(t *testing.T) {
	if outcome, detail := ivr.EvalCondition(nil, nil); outcome != "default" || detail != ": otherwise" {
		t.Fatalf("EvalCondition(nil) = (%q, %q)", outcome, detail)
	}
}

func TestConditionOutcome(t *testing.T) {
	flow := func(conds ...string) *ivr.Flow {
		f := &ivr.Flow{EntryNode: "c", Nodes: []ivr.Node{{ID: "c", Type: ivr.NodeCondition}, {ID: "h", Type: ivr.NodeHangup}}}
		for _, c := range conds {
			f.Edges = append(f.Edges, ivr.Edge{From: "c", To: "h", Condition: c})
		}
		return f
	}
	tests := []struct {
		name    string
		edges   []string
		outcome string
		want    string
	}{
		{"rule edge wired", []string{"rule:a", "default"}, "rule:a", "rule:a"},
		{"rule edge missing, default wired", []string{"default"}, "rule:a", "default"},
		{"neither wired", nil, "rule:a", "rule:a"},
		{"default stays default", []string{"rule:a"}, "default", "default"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ivr.ConditionOutcome(flow(tt.edges...), "c", tt.outcome); got != tt.want {
				t.Fatalf("ConditionOutcome = %q, want %q", got, tt.want)
			}
		})
	}
}
