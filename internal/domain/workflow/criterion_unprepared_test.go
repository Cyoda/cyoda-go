package workflow

import (
	"encoding/json"
	"testing"

	spi "github.com/cyoda/cyoda-go-spi"
)

// An unprepared local unit fails closed: the zero spi.PreparedFilter matches
// every entity, so a unit evaluated before prepareLocalUnits set it must
// refuse rather than match.
func TestCritLocal_UnpreparedRefuses(t *testing.T) {
	entity := &spi.Entity{Data: json.RawMessage(`{"n":1}`)}
	unit := &critLocal{ptr: "", cond: mustParse(t, `{"type":"simple","jsonPath":"$.n","operatorType":"EQUALS","value":2}`)}

	matched, err := unit.eval(nil, nil, entity, nil)
	if err == nil {
		t.Fatalf("an unprepared local unit evaluated without error (matched=%v)", matched)
	}
	if matched {
		t.Fatal("an unprepared local unit matched")
	}
}

// An unprepared pre-check fails closed too, and the function condition makes
// no callout.
func TestCritFunction_UnpreparedPreCheckRefuses(t *testing.T) {
	entity := &spi.Entity{Data: json.RawMessage(`{"n":1}`)}
	fn := &critFunction{
		ptr:      "",
		preCheck: &critLocal{ptr: "/function/criterion", cond: mustParse(t, `{"type":"simple","jsonPath":"$.n","operatorType":"EQUALS","value":2}`)},
	}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("an unprepared pre-check went on to the callout: %v", r)
		}
	}()
	var rec []functionRecord
	matched, err := fn.eval(&Engine{}, &criterionContext{}, entity, &rec)
	if err == nil {
		t.Fatalf("an unprepared pre-check evaluated without error (matched=%v)", matched)
	}
	if matched {
		t.Fatal("a function condition with an unprepared pre-check matched")
	}
}
