package handlers

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSplitCondText(t *testing.T) {
	for text, want := range map[string][]string{
		"1,4-dioxane, 2-propanol":              {"1,4-dioxane", "2-propanol"},
		"K2CO3,4-DMAP; N,N-dimethylformamide":  {"K2CO3", "4-DMAP", "N,N-dimethylformamide"},
		"Pd(OAc)2 (5 mol%, dry), 2 equiv NaH":  {"Pd(OAc)2", "NaH"},
		"DMF, 80 °C, 2 h, 12-16 h, rt, 10 bar": {"DMF"},
	} {
		if got := splitCondText(text); !reflect.DeepEqual(got, want) {
			t.Errorf("splitCondText(%q) = %q, want %q", text, got, want)
		}
	}
}

func TestCDXMLEntries_IntermediateKeepsBothRolesInOrder(t *testing.T) {
	doc := `<CDXML><page><fragment id="1"/><group id="8"><fragment id="2"/></group><fragment id="3"/>
<fragment id="4"><n><t><s>OH</s></t></n></fragment><t id="5"><s>2-propanol</s></t>
<scheme><step ReactionStepReactants="1" ReactionStepProducts="8" ReactionStepObjectsAboveArrow="4 5"/>
<step ReactionStepReactants="8" ReactionStepProducts="3"/></scheme></page></CDXML>`
	got, err := cdxmlEntries([]byte(doc), map[string]string{"1": "C", "2": "CC", "3": "CCC", "4": "CO"})
	if err != nil {
		t.Fatal(err)
	}
	want := []BatchEntry{
		{"C", "Reactant (R1)"}, {"CO", "Reagent (R1)"}, {"2-propanol", "Reagent (R1)"}, {"CC", "Product (R1)"},
		{"CC", "Reactant (R2)"}, {"CCC", "Product (R2)"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestCDXMLEntries_LargeDocumentIsFast(t *testing.T) {
	var b strings.Builder
	b.WriteString("<CDXML><page>")
	ids := make([]string, maxCDXMLRefs)
	for i := range ids {
		ids[i] = fmt.Sprint(i)
	}
	for i := range 100_000 {
		fmt.Fprintf(&b, `<t id="%d">x</t>`, i)
	}
	b.WriteString(`<scheme><step ReactionStepReactants="` + strings.Join(ids, " ") + `"/></scheme></page></CDXML>`)
	start := time.Now()
	if _, err := cdxmlEntries([]byte(b.String()), nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %v", d)
	}
}
