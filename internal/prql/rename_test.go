package prql

import "testing"

// TestRenameColumnInExpr pins the CHECK-text rewrite: identifier references to
// the old name are replaced, string literals and other text are preserved, and
// a backtick-quoted identifier is rewritten too.
func TestRenameColumnInExpr(t *testing.T) {
	tests := []struct {
		name string
		text string
		old  string
		new  string
		want string
	}{
		{"simple", "age >= 0", "age", "years", "years >= 0"},
		{"repeated", "age >= 0 && age <= 150", "age", "years", "years >= 0 && years <= 150"},
		{"no match", "name != ''", "age", "years", "name != ''"},
		{"other column", "b > age", "age", "years", "b > years"},
		{"string literal untouched", "name == 'age'", "age", "years", "name == 'age'"},
		{"quoted identifier", "`age` >= 0", "age", "years", "years >= 0"},
		{"case-insensitive", "AGE >= 0", "age", "years", "years >= 0"},
		{"prefix not matched", "age_limit > 0", "age", "years", "age_limit > 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := RenameColumnInExpr(tt.text, tt.old, tt.new)
			if err != nil {
				t.Fatalf("RenameColumnInExpr: %v", err)
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
