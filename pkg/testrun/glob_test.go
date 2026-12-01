package testrun

import "testing"

func TestMatchPath(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"plumber/ppl/test/**/*_test.exs", "plumber/ppl/test/foo_test.exs", true},
		{"plumber/ppl/test/**/*_test.exs", "plumber/ppl/test/a/b/c/foo_test.exs", true},
		{"plumber/ppl/test/**/*_test.exs", "plumber/ppl/test/foo.exs", false},
		{"plumber/ppl/test/**/*_test.exs", "plumber/ppl/lib/foo_test.exs", false},
		{"plumber/ppl/lib/**", "plumber/ppl/lib/ppl/x.ex", true},
		{"plumber/ppl/lib/**", "plumber/ppl/lib", true},
		{"front/test/browser/**", "front/test/browser/a/b_test.exs", true},
		{"**/*_test.go", "pkg/a/b_test.go", true},
		{"**/*_test.go", "b_test.go", true},
		{"*_test.go", "pkg/b_test.go", false},
		{"front/test/front*/**/*_test.exs", "front/test/front_web/x/y_test.exs", true},
		{"a/?/c", "a/b/c", true},
		{"a/[bc]/d", "a/c/d", true},
		{"a/**/**/d", "a/d", true},
	}
	for _, tc := range cases {
		if got := MatchPath(tc.pattern, tc.name); got != tc.want {
			t.Errorf("MatchPath(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
}

func TestMatchName(t *testing.T) {
	cases := []struct {
		pattern, name string
		want          bool
	}{
		{"*: QA", "Ppl: QA", true},
		{"*: QA", "Ppl: Integration QA", false},
		{"*QA", "Ppl: Integration QA", true},
		{"*: QA", "ppl: qa", false},
		{"Credo", "Credo", true},
		{"Credo", "HooksReceiver Credo", false},
		{"*Credo", "HooksReceiver Credo", true},
		{"Test - ?/2", "Test - 1/2", true},
		{"a[b]", "a[b]", true}, // brackets are literal in include rules
		{"*", "", true},
		{"", "x", false},
	}
	for _, tc := range cases {
		if got := MatchName(tc.pattern, tc.name); got != tc.want {
			t.Errorf("MatchName(%q, %q) = %v, want %v", tc.pattern, tc.name, got, tc.want)
		}
	}
}
