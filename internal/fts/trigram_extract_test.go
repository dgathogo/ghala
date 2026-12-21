package fts_test

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/fts"
)

func TestExtractMandatoryTrigramsLiteral(t *testing.T) {
	if _, _, err := fts.ExtractMandatoryTrigrams("bad\xff", false); !errors.Is(err, fts.ErrInvalidUTF8) {
		t.Errorf("invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}

	for _, short := range []string{"", "a", "ab", "äö"} {
		tris, acc, err := fts.ExtractMandatoryTrigrams(short, false)
		if err != nil || acc || len(tris) != 0 {
			t.Errorf(
				"ExtractMandatoryTrigrams(%q, false) = (%v, %v, %v), want (nil, false, nil)",
				short,
				tris,
				acc,
				err,
			)
		}
	}

	tris, acc, err := fts.ExtractMandatoryTrigrams("ABABA", false)
	if err != nil || !acc || !slices.Equal(tris, []string{"aba", "bab"}) {
		t.Errorf("ABABA = (%v, %v, %v), want ([aba bab], true, nil)", tris, acc, err)
	}

	trisU, accU, err := fts.ExtractMandatoryTrigrams("Café", false)
	if err != nil || !accU || !slices.Equal(trisU, []string{"afé", "caf"}) {
		t.Errorf("Café = (%v, %v, %v), want ([afé caf], true, nil)", trisU, accU, err)
	}
}

func TestExtractMandatoryTrigramsRegexCases(t *testing.T) {
	if _, _, err := fts.ExtractMandatoryTrigrams("bad\xff", true); !errors.Is(err, fts.ErrInvalidUTF8) {
		t.Errorf("invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}
	if _, _, err := fts.ExtractMandatoryTrigrams("[unclosed", true); !errors.Is(err, fts.ErrInvalidRegex) {
		t.Errorf("invalid regex err = %v, want ErrInvalidRegex", err)
	}

	cases := []struct {
		pattern   string
		wantAcc   bool
		wantSub   []string // every trigram here must appear in extracted set
		wantExact []string // if non-nil, exact extracted set
	}{
		{`foo.*bar`, true, []string{"foo", "bar"}, []string{"bar", "foo"}},
		{`(alpha|alphabeta).*gamma`, true, []string{"alp", "lph", "pha", "gam", "amm", "mma"}, nil},
		{`(?i)PostgreSQL`, true, []string{"tgr", "gre"}, nil},
		{`[0-9]+abc`, true, []string{"abc"}, []string{"abc"}},
		{`a?def`, true, []string{"def"}, []string{"def"}},
		{`ab(cd|ce)fg`, true, []string{"abc"}, []string{"abc"}},
		{`(xy){2,}`, true, []string{"xyx", "yxy"}, []string{"xyx", "yxy"}},
		{`ab`, false, nil, nil},
		{`a?bc`, false, nil, nil},
		{`.*`, false, nil, nil},
		{`(foo|bar)`, false, nil, nil},
		{`[^\x00-\x{10ffff}]`, false, nil, nil},
		{`(a|b|c|d){2,3}xyz`, true, []string{"xyz"}, nil},
		{`(?:ab|cd){0,2}efg`, true, []string{"efg"}, nil},
	}

	for _, tc := range cases {
		tris, acc, err := fts.ExtractMandatoryTrigrams(tc.pattern, true)
		if err != nil {
			t.Errorf("ExtractMandatoryTrigrams(%q) err = %v", tc.pattern, err)
			continue
		}
		if acc != tc.wantAcc {
			t.Errorf("ExtractMandatoryTrigrams(%q) acc = %v, want %v (tris=%v)", tc.pattern, acc, tc.wantAcc, tris)
		}
		if tc.wantExact != nil && !slices.Equal(tris, tc.wantExact) {
			t.Errorf("ExtractMandatoryTrigrams(%q) = %v, want exact %v", tc.pattern, tris, tc.wantExact)
		}
		for _, sub := range tc.wantSub {
			if !slices.Contains(tris, sub) {
				t.Errorf("ExtractMandatoryTrigrams(%q) = %v, missing %q", tc.pattern, tris, sub)
			}
		}
	}
}

func TestExtractMandatoryTrigramsZeroFalseNegatives(t *testing.T) {
	patterns := []string{
		`foo.*bar`,
		`(alpha|alphabeta).*gamma`,
		`(?i)PostgreSQL`,
		`[0-9]+abc`,
		`a?def`,
		`ab`,
		`(?i)test`,
		`(?i)kilo`,
		`(?i)sigma`,
		`(?i)kelvin`,
		`^prefix.*suffix$`,
		`prefix\b.*suffix`,
		`(ab){2,4}`,
		`(ab){2,}`,
		`(xyz){1,3}`,
		`a(bc|bd)ef`,
		`(pre|pref)fix`,
		`café.*latte`,
		`(?i)café`,
		`[^\x00-\x{10ffff}]|xyz`,
		`(a|b)+cdef`,
		`[a-z]{2}hello`,
		`hello[a-z]?world`,
		`(\d{4})-(\d{2})-(\d{2})`,
		`select\s+from`,
		`block[-_ ]max`,
		`(?i)bm25f`,
		`(?m)^line.*end$`,
		`(?s)dot.all`,
		`(?:noncap)+mark`,
		`a+b+cdef`,
		`(cat|cater|caterpillar)`,
		`(dog|dogma).*bark`,
		`x(yz|yw)z`,
		`123(45|46)78`,
		`(?i)straße`,
		`(?i)über`,
		`αβγδε`,
		`(?i)αβγ`,
		`日本語テスト`,
		`(one|two)_(three|four)`,
		`a*bcde*f`,
		`[A-Z]+end`,
		`foo\s*bar`,
		`(ab|cd)+efg`,
		`(pq|pqr)stu`,
		`m(n|o)?pqr`,
		`(ab){0,2}cde`,
		`ver[0-9]+\.release`,
		`ghala_fts`,
		`(?i)ghala_fts`,
	}

	corpus := []string{
		"",
		"ab",
		"abc",
		"foo bar",
		"foo123bar",
		"alpha and gamma",
		"alphabeta-test-gamma",
		"PostgreSQL",
		"postgresql",
		"po\u017ftgre\u017fql",
		"te\u017ft",
		"TEST",
		"\u212aILO",
		"kilo",
		"SIGMA",
		"ςigma",
		"kelvin",
		"\u212aelvin",
		"prefix middle suffix",
		"prefix\tsuffix",
		"abab",
		"ababab",
		"abababab",
		"xyz",
		"xyzxyz",
		"abcef",
		"abdef",
		"prefix",
		"preffix",
		"café hot latte",
		"CAFÉ",
		"zzcdef",
		"xyhello",
		"helloworld",
		"helloaworld",
		"2026-12-13",
		"select   from",
		"block-max",
		"block_max",
		"BM25F",
		"line one\nline two end",
		"dot\nall",
		"noncapmark",
		"aaabbbcdef",
		"cat",
		"caterpillar",
		"dogma barks loudly",
		"xyzz",
		"xywz",
		"1234578",
		"1234678",
		"STRASSE",
		"Straße",
		"ÜBER",
		"αβγδε",
		"ΑΒΓ",
		"日本語テストケース",
		"one_three",
		"bcdef",
		"ZZend",
		"foobar",
		"abcdefg",
		"pqstu",
		"pqrstu",
		"mpqr",
		"mnopqr",
		"cde",
		"abcde",
		"ver12.release",
		"ghala_fts",
		"GHALA_FT\u017f",
	}

	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		tris, acc, err := fts.ExtractMandatoryTrigrams(pat, true)
		if err != nil {
			t.Fatalf("ExtractMandatoryTrigrams(%q): %v", pat, err)
		}
		if acc && len(tris) == 0 {
			t.Fatalf("ExtractMandatoryTrigrams(%q): acc=true with 0 trigrams", pat)
		}
		for _, sample := range corpus {
			if !re.MatchString(sample) {
				continue
			}
			ft, err := fts.TokenizeTrigrams(sample)
			if err != nil {
				t.Fatalf("TokenizeTrigrams(%q): %v", sample, err)
			}
			for _, tri := range tris {
				if ft.Freqs[tri] == 0 {
					t.Fatalf("FALSE NEGATIVE: pattern=%q matched %q, missing mandatory trigram %q (doc trigrams=%v)",
						pat, sample, tri, ft.Freqs)
				}
			}
		}
	}

	// Literal zero-false-negative property check on same corpus.
	literals := []string{"foo", "bar", "café", "Café", "AB", "ghala", "123", "日本語"}
	for _, lit := range literals {
		tris, acc, err := fts.ExtractMandatoryTrigrams(lit, false)
		if err != nil {
			t.Fatalf("literal %q: %v", lit, err)
		}
		for _, sample := range corpus {
			if !strings.Contains(sample, lit) {
				continue
			}
			if !acc {
				continue
			}
			ft, err := fts.TokenizeTrigrams(sample)
			if err != nil {
				t.Fatalf("TokenizeTrigrams(%q): %v", sample, err)
			}
			for _, tri := range tris {
				if ft.Freqs[tri] == 0 {
					t.Fatalf("LITERAL FALSE NEGATIVE: lit=%q in %q, missing %q", lit, sample, tri)
				}
			}
		}
	}
}

func TestExtractMandatoryTrigramsBoundedExpansionAndConcat(t *testing.T) {
	// Nested bounded repeat amplification must stay fast, bounded, and sound.
	ampPat := `(?:a|b|c|d)(?:(?:(?:abcdefgh){3}){3}){4}`
	tris, acc, err := fts.ExtractMandatoryTrigrams(ampPat, true)
	if err != nil {
		t.Fatalf("ExtractMandatoryTrigrams(ampPat): %v", err)
	}
	if acc {
		sample := "a" + strings.Repeat("abcdefgh", 3*3*4)
		ft, err := fts.TokenizeTrigrams(sample)
		if err != nil {
			t.Fatal(err)
		}
		for _, tri := range tris {
			if ft.Freqs[tri] == 0 {
				t.Fatalf("FALSE NEGATIVE on bounded repeat pattern: missing %q", tri)
			}
		}
	}

	// Single-exact concat exceeding exact cap must still retain boundary trigrams.
	longConcat := `(ab)(` + strings.Repeat("c", 255) + `)`
	longTris, longAcc, err := fts.ExtractMandatoryTrigrams(longConcat, true)
	if err != nil {
		t.Fatalf("ExtractMandatoryTrigrams(longConcat): %v", err)
	}
	if !longAcc || !slices.Contains(longTris, "abc") {
		t.Fatalf("longConcat lost boundary trigram 'abc': acc=%v tris=%v", longAcc, longTris)
	}

	// 1,000-segment concatenation must complete quickly and soundly.
	var sb strings.Builder
	var doc strings.Builder
	for i := range 1000 {
		if i > 0 {
			sb.WriteString(".*")
			doc.WriteByte(' ')
		}
		tok := "abc"
		sb.WriteString(tok)
		doc.WriteString(tok)
	}
	catTris, catAcc, err := fts.ExtractMandatoryTrigrams(sb.String(), true)
	if err != nil {
		t.Fatalf("ExtractMandatoryTrigrams(1000-concat): %v", err)
	}
	if catAcc {
		ft, err := fts.TokenizeTrigrams(doc.String())
		if err != nil {
			t.Fatal(err)
		}
		for _, tri := range catTris {
			if ft.Freqs[tri] == 0 {
				t.Fatalf("FALSE NEGATIVE on 1000-concat: missing %q", tri)
			}
		}
	}
}
