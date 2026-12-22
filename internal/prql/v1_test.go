package prql

import (
	"strings"
	"testing"
)

func TestV1ReturnsRowsAndLimitPlumbing(t *testing.T) {
	tests := []struct {
		src  string
		want bool
	}{
		{"from users | take 5", true},
		{"explain from users", true},
		{"explain analyze from users", true},
		{"insert users [ { id = 1 } ] | returning { id }", true},
		{`from users | update { name = "a" } | returning { id }`, true},
		{"from users | delete | returning { id }", true},
		{"insert users [ { id = 1 } ]", false},
		{`from users | update { name = "a" }`, false},
		{"from users | delete", false},
		{"create table t { id = int }", false},
		{"create view v = (from users)", false},
		{"let x = 1", false},
		{"begin", false},
		{"begin read only", false},
		{"commit", false},
		{"vacuum", false},
	}
	for _, tt := range tests {
		stmts, err := ParseStatements(tt.src)
		if err != nil {
			t.Fatalf("ParseStatements(%q) err = %v", tt.src, err)
		}
		if len(stmts) != 1 {
			t.Fatalf("ParseStatements(%q) len = %d, want 1", tt.src, len(stmts))
		}
		if got := stmts[0].ReturnsRows(); got != tt.want {
			t.Errorf("%q ReturnsRows() = %v, want %v", tt.src, got, tt.want)
		}
	}

	big := `insert t [ { b = x"` + strings.Repeat("aa", 600*1024) + `" } ]`
	if _, err := ParseStatements(big); err == nil {
		t.Error("ParseStatements(>1 MiB) succeeded, want error")
	}
	if stmts, err := ParseStatementsWithLimit(big, 2*1024*1024); err != nil || len(stmts) != 1 {
		t.Errorf("ParseStatementsWithLimit err=%v len=%d", err, len(stmts))
	}
}
