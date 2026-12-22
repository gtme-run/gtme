package planner

import (
	"reflect"
	"testing"
)

func TestRenameOutput(t *testing.T) {
	st := &Step{As: map[string]string{"ask.answers": "detail.answers"}}
	in := map[string]any{"ask.answers": "yes", "title": "CFO"}
	fields, conf, err := st.RenameOutput(in, map[string]float64{"ask.answers": 0.7, "title": 0.9})
	if err != nil {
		t.Fatal(err)
	}
	if want := (map[string]any{"detail.answers": "yes", "title": "CFO"}); !reflect.DeepEqual(fields, want) {
		t.Errorf("fields = %v, want %v", fields, want)
	}
	if want := (map[string]float64{"detail.answers": 0.7, "title": 0.9}); !reflect.DeepEqual(conf, want) {
		t.Errorf("confidence = %v, want %v", conf, want)
	}

	// An open-ended adapter can emit a field the plan never saw: landing on
	// the mapped name is refused, not overwritten.
	if _, _, err := st.RenameOutput(map[string]any{"ask.answers": "yes", "detail.answers": "no"}, nil); err == nil {
		t.Error("two fields under one name were accepted")
	}

	if got, _, err := (&Step{}).RenameOutput(in, nil); err != nil || !reflect.DeepEqual(got, in) {
		t.Errorf("a step without as: = %v, %v; want its fields untouched", got, err)
	}
}

// A map can't swap two of the adapter's names, or shift one onto another:
// each would then mean something else in this step than everywhere else.
func TestCheckAsRefusesTheAdaptersOtherNames(t *testing.T) {
	provides := []string{"ask.answers", "ask.note", "title"}
	for _, as := range []map[string]string{
		{"ask.answers": "ask.note", "ask.note": "ask.answers"},
		{"ask.answers": "ask.note", "ask.note": "detail.note"},
	} {
		if msgs := checkAs("detail", "fixture/ask", as, provides); len(msgs) == 0 {
			t.Errorf("checkAs(%v) accepted", as)
		}
	}
	if msgs := checkAs("detail", "fixture/ask", map[string]string{"ask.answers": "detail.answers", "ask.note": "detail.note"}, provides); len(msgs) != 0 {
		t.Errorf("a plain map was refused: %v", msgs)
	}
}
