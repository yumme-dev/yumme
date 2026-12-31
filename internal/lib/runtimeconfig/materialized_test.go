package runtimeconfig

import (
	"fmt"
	"strings"
	"testing"
)

func TestValidateMaterializedBudgets(t *testing.T) {
	t.Run("variable count", func(t *testing.T) {
		m := Materialized{Variables: map[string]string{}}
		for i := 0; i < 201; i++ {
			m.Variables[fmt.Sprint(i)] = ""
		}
		if ValidateMaterialized(m) == nil {
			t.Fatal("accepted 201 variables")
		}
	})
	t.Run("expanded value", func(t *testing.T) {
		m := Materialized{Variables: map[string]string{"A": strings.Repeat("x", 65537)}}
		if ValidateMaterialized(m) == nil {
			t.Fatal("accepted oversized value")
		}
	})
	t.Run("secret includes files and environment keys", func(t *testing.T) {
		m := Materialized{Variables: map[string]string{}, Files: map[string]string{"/f": strings.Repeat("x", 900<<10)}}
		m.View.Files = []ConfigFile{{Path: "/f", Sensitive: true}}
		m.View.Variables = []Variable{{Name: "A", Sensitive: true}}
		m.Variables["A"] = "x"
		if ValidateMaterialized(m) == nil {
			t.Fatal("accepted oversized Secret")
		}
	})
}

func TestValidateMaterializedValueEncodingAndTotal(t *testing.T) {
	for _, value := range []string{"bad\x00value", string([]byte{0xff})} {
		if ValidateMaterialized(Materialized{Variables: map[string]string{"A": value}}) == nil {
			t.Fatal("invalid encoding accepted")
		}
	}
	m := Materialized{Variables: map[string]string{}, Files: map[string]string{}}
	for i := 0; i < 33; i++ {
		m.Variables[fmt.Sprint(i)] = strings.Repeat("a", 64<<10)
	}
	if ValidateMaterialized(m) == nil {
		t.Fatal("oversized total accepted")
	}
}
