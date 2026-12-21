package fts_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"ghala.dev/internal/fts"
)

func collectTestTerms(root fts.QueryNode) []string {
	if root == nil {
		return nil
	}
	set := make(map[string]struct{})
	var walk func(fts.QueryNode)
	walk = func(n fts.QueryNode) {
		switch node := n.(type) {
		case *fts.TermNode:
			set[node.Term] = struct{}{}
		case *fts.PhraseNode:
			for _, t := range node.Terms {
				set[t] = struct{}{}
			}
		case *fts.AndNode:
			for _, c := range node.Children {
				walk(c)
			}
		case *fts.OrNode:
			for _, c := range node.Children {
				walk(c)
			}
		case *fts.NotNode:
		}
	}
	walk(root)
	terms := make([]string, 0, len(set))
	for t := range set {
		terms = append(terms, t)
	}
	slices.Sort(terms)
	return terms
}

func TestParseQueryStrictAndForgiving(t *testing.T) {
	// Strict: explicit AND, OR, NOT, -term, phrases, parentheses, prefix.
	q, err := fts.ParseQuery(
		`("block max" OR wand*) AND recovery -deprecated`,
		fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerWords},
	)
	if err != nil {
		t.Fatalf("strict parse failed: %v", err)
	}
	if q.IsEmpty() {
		t.Fatalf("expected non-empty query")
	}
	wantTerms := []string{"block", "max", "recovery", "wand"}
	if got := collectTestTerms(q.Root); !slices.Equal(got, wantTerms) {
		t.Errorf("Terms = %v, want %v", got, wantTerms)
	}
	andNode, ok := q.Root.(*fts.AndNode)
	if !ok || len(andNode.Children) != 3 {
		t.Fatalf("Root = %#v, want 3-child AndNode", q.Root)
	}
	orNode, ok := andNode.Children[0].(*fts.OrNode)
	if !ok || len(orNode.Children) != 2 {
		t.Fatalf("child[0] = %#v, want 2-child OrNode", andNode.Children[0])
	}
	if ph, ok := orNode.Children[0].(*fts.PhraseNode); !ok || !slices.Equal(ph.Terms, []string{"block", "max"}) {
		t.Errorf("or[0] = %#v, want PhraseNode([block max])", orNode.Children[0])
	}
	if tn, ok := orNode.Children[1].(*fts.TermNode); !ok || tn.Term != "wand" || !tn.Prefix {
		t.Errorf("or[1] = %#v, want prefix TermNode(wand*)", orNode.Children[1])
	}
	if nn, ok := andNode.Children[2].(*fts.NotNode); !ok {
		t.Errorf("child[2] = %#v, want NotNode", andNode.Children[2])
	} else if tn, ok := nn.Child.(*fts.TermNode); !ok || tn.Term != "deprecated" {
		t.Errorf("NotNode child = %#v, want TermNode(deprecated)", nn.Child)
	}

	// Lowercase and/or/not are ordinary terms, not operators.
	qLow, err := fts.ParseQuery(
		`bread and butter`,
		fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerWords},
	)
	if err != nil {
		t.Fatalf("lowercase and failed: %v", err)
	}
	if got := collectTestTerms(qLow.Root); !slices.Equal(got, []string{"and", "bread", "butter"}) {
		t.Errorf("lowercase Terms = %v", got)
	}

	// Strict implicit adjacency is AND.
	qImp, err := fts.ParseQuery(`alpha beta`, fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerWords})
	if err != nil {
		t.Fatalf("strict implicit AND failed: %v", err)
	}
	if _, ok := qImp.Root.(*fts.AndNode); !ok {
		t.Errorf("strict implicit root = %T, want *fts.AndNode", qImp.Root)
	}

	// Forgiving implicit adjacency is OR (disjunctive bag-of-terms), while explicit AND works.
	qForg, err := fts.ParseQuery(`alpha beta`, fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords})
	if err != nil {
		t.Fatalf("forgiving bag-of-terms failed: %v", err)
	}
	if _, ok := qForg.Root.(*fts.OrNode); !ok {
		t.Errorf("forgiving implicit root = %T, want *fts.OrNode", qForg.Root)
	}
	qForgAnd, err := fts.ParseQuery(
		`alpha AND beta -gamma`,
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords},
	)
	if err != nil {
		t.Fatalf("forgiving explicit AND/- failed: %v", err)
	}
	if an, ok := qForgAnd.Root.(*fts.AndNode); !ok || len(an.Children) != 3 {
		t.Errorf("forgiving explicit AND/- root = %#v, want 3-child AndNode", qForgAnd.Root)
	}
}

func TestParseQueryStrictErrors(t *testing.T) {
	badStrict := []string{
		"",
		"   ",
		"???",
		`"unclosed quote`,
		`""`,
		`"..."`,
		"(alpha beta",
		"alpha beta)",
		"()",
		"AND alpha",
		"alpha OR",
		"alpha AND OR beta",
		"NOT",
		"-",
		"-alpha",
		"NOT alpha",
		"alpha OR -beta",
		"foo *",
	}
	for _, q := range badStrict {
		if _, err := fts.ParseQuery(
			q,
			fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerWords},
		); !errors.Is(
			err,
			fts.ErrInvalidQuery,
		) {
			t.Errorf("strict ParseQuery(%q) err = %v, want ErrInvalidQuery", q, err)
		}
	}
}

func TestParseQueryForgivingDegradation(t *testing.T) {
	messy := []struct {
		in        string
		wantEmpty bool
		wantTerms []string
	}{
		{"", true, nil},
		{"   ?!@#$  ", true, nil},
		{"-onlyneg", true, nil},
		{"NOT onlyneg", true, nil},
		{"AND OR NOT", true, nil},
		{`"unclosed phrase`, false, []string{"phrase", "unclosed"}},
		{`(alpha OR beta`, false, []string{"alpha", "beta"}},
		{`alpha) AND OR (beta`, false, []string{"alpha", "beta"}},
		{`alpha OR -beta`, false, []string{"alpha"}},
		{`!!! hello... world???`, false, []string{"hello", "world"}},
	}
	for _, tc := range messy {
		got, err := fts.ParseQuery(tc.in, fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords})
		if err != nil {
			t.Errorf("forgiving ParseQuery(%q) unexpected err = %v", tc.in, err)
			continue
		}
		if got.IsEmpty() != tc.wantEmpty {
			t.Errorf(
				"forgiving ParseQuery(%q) IsEmpty = %v, want %v (root=%#v)",
				tc.in,
				got.IsEmpty(),
				tc.wantEmpty,
				got.Root,
			)
		}
		if gotTerms := collectTestTerms(got.Root); !slices.Equal(gotTerms, tc.wantTerms) {
			t.Errorf("forgiving ParseQuery(%q) Terms = %v, want %v", tc.in, gotTerms, tc.wantTerms)
		}
	}

	// Invalid UTF-8 must error even in forgiving mode.
	if _, err := fts.ParseQuery(
		"bad\xff",
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords},
	); !errors.Is(
		err,
		fts.ErrInvalidUTF8,
	) {
		t.Errorf("forgiving invalid UTF-8 err = %v, want ErrInvalidUTF8", err)
	}
	if _, err := fts.ParseQuery(
		"ok",
		fts.ParseOptions{Mode: "badmode", Tokenizer: fts.TokenizerWords},
	); !errors.Is(
		err,
		fts.ErrInvalidMode,
	) {
		t.Errorf("bad mode err = %v, want ErrInvalidMode", err)
	}
	if _, err := fts.ParseQuery(
		"ok",
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: "badtok"},
	); !errors.Is(
		err,
		fts.ErrInvalidTokenizer,
	) {
		t.Errorf("bad tokenizer err = %v, want ErrInvalidTokenizer", err)
	}
}

func TestParseQueryTrigramAndColumns(t *testing.T) {
	// Trigram query tokenization.
	qt, err := fts.ParseQuery("hello", fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerTrigram})
	if err != nil {
		t.Fatalf("trigram parse failed: %v", err)
	}
	if got := collectTestTerms(qt.Root); !slices.Equal(got, []string{"ell", "hel", "llo"}) {
		t.Errorf("trigram Terms = %v, want [ell hel llo]", got)
	}

	// Short (<3 rune) term on trigram index.
	qShortForg, err := fts.ParseQuery("go", fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerTrigram})
	if err != nil || !qShortForg.IsEmpty() {
		t.Errorf("forgiving short trigram = (%+v, %v), want empty nil", qShortForg, err)
	}
	if _, err := fts.ParseQuery(
		"go",
		fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerTrigram},
	); !errors.Is(
		err,
		fts.ErrInvalidQuery,
	) {
		t.Errorf("strict short trigram err = %v, want ErrInvalidQuery", err)
	}

	// Optional column scoping with AllowedColumns.
	opts := fts.ParseOptions{
		Mode:           fts.ModeStrict,
		Tokenizer:      fts.TokenizerWords,
		AllowedColumns: []string{"title", "body"},
	}
	qc, err := fts.ParseQuery(`title:ghala AND body:"fast fts"`, opts)
	if err != nil {
		t.Fatalf("ParseQuery column scope failed: %v", err)
	}
	an := qc.Root.(*fts.AndNode)
	if tn, ok := an.Children[0].(*fts.TermNode); !ok || tn.Column != "title" || tn.Term != "ghala" {
		t.Errorf("child[0] = %#v", an.Children[0])
	}
	if ph, ok := an.Children[1].(*fts.PhraseNode); !ok || ph.Column != "body" ||
		!slices.Equal(ph.Terms, []string{"fast", "fts"}) {
		t.Errorf("child[1] = %#v", an.Children[1])
	}

	// Unknown column in strict errors, in forgiving degrades to tokens.
	if _, err := fts.ParseQuery(`unknown:val`, opts); !errors.Is(err, fts.ErrInvalidQuery) {
		t.Errorf("strict unknown col err = %v, want ErrInvalidQuery", err)
	}
	optsForg := opts
	optsForg.Mode = fts.ModeForgiving
	qf, err := fts.ParseQuery(`unknown:val`, optsForg)
	if err != nil || !slices.Equal(collectTestTerms(qf.Root), []string{"unknown", "val"}) {
		t.Errorf("forgiving unknown col = (%+v, %v)", qf, err)
	}

	// Column-scoped parenthesized group and multi-token/hyphenated prefix + escaped quote phrase.
	qGroup, err := fts.ParseQuery(`title:(alpha OR "beta \"gamma\"" -delta) AND foo-bar*`, opts)
	if err != nil {
		t.Fatalf("column group failed: %v", err)
	}
	if got := collectTestTerms(qGroup.Root); !slices.Equal(got, []string{"alpha", "bar", "beta", "foo", "gamma"}) {
		t.Errorf("qGroup Terms = %v", got)
	}
	qGroupOr := qGroup.Root.(*fts.AndNode).Children[0].(*fts.OrNode)
	if tn, ok := qGroupOr.Children[0].(*fts.TermNode); !ok || tn.Column != "title" {
		t.Errorf("group term col = %#v", qGroupOr.Children[0])
	}

	// Trigram phrase parsing (valid and <3 rune).
	qTriPh, err := fts.ParseQuery(`"hi world"`, fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerTrigram})
	if err != nil || !slices.Contains(collectTestTerms(qTriPh.Root), "wor") {
		t.Errorf("trigram phrase = (%+v, %v)", qTriPh, err)
	}
	if _, err := fts.ParseQuery(
		`"hi"`,
		fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerTrigram},
	); !errors.Is(
		err,
		fts.ErrInvalidQuery,
	) {
		t.Errorf("strict short trigram phrase err = %v", err)
	}
	if q, err := fts.ParseQuery(
		`"hi"`,
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerTrigram},
	); err != nil ||
		!q.IsEmpty() {
		t.Errorf("forgiving short trigram phrase = (%+v, %v)", q, err)
	}

	// Deep nesting cap in strict vs forgiving.
	deep := strings.Repeat("(", 70) + "hello" + strings.Repeat(")", 70)
	if _, err := fts.ParseQuery(
		deep,
		fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerWords},
	); !errors.Is(
		err,
		fts.ErrInvalidQuery,
	) {
		t.Errorf("deep strict nesting err = %v, want ErrInvalidQuery", err)
	}
	if _, err := fts.ParseQuery(
		deep,
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords},
	); err != nil {
		t.Errorf("deep forgiving nesting err = %v", err)
	}

	// Nested OrNode sanitization inside AndNode in ModeForgiving.
	qNestedOr, err := fts.ParseQuery(
		`alpha AND (beta OR -gamma)`,
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords},
	)
	if err != nil {
		t.Fatalf("nested OrNode forgiving failed: %v", err)
	}
	anNested, ok := qNestedOr.Root.(*fts.AndNode)
	if !ok || len(anNested.Children) != 2 {
		t.Fatalf("nested OrNode root = %#v, want 2-child AndNode", qNestedOr.Root)
	}
	if tn, ok := anNested.Children[1].(*fts.TermNode); !ok || tn.Term != "beta" {
		t.Errorf("sanitized inner OrNode = %#v, want TermNode(beta)", anNested.Children[1])
	}

	qAllNegOr, err := fts.ParseQuery(
		`alpha AND (-beta OR -gamma)`,
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords},
	)
	if err != nil {
		t.Fatalf("all-neg inner OrNode forgiving failed: %v", err)
	}
	if tn, ok := qAllNegOr.Root.(*fts.TermNode); !ok || tn.Term != "alpha" {
		t.Errorf("all-neg inner OrNode root = %#v, want TermNode(alpha)", qAllNegOr.Root)
	}

	// Column scope must not leak across an empty/punctuation phrase in ModeForgiving.
	qLeak, err := fts.ParseQuery(`title:"???" foo`, optsForg)
	if err != nil {
		t.Fatalf("title:\"???\" foo failed: %v", err)
	}
	if tn, ok := qLeak.Root.(*fts.TermNode); !ok || tn.Term != "foo" || tn.Column != "" {
		t.Errorf("column scope leaked: got %#v, want TermNode{Column:\"\", Term:\"foo\"}", qLeak.Root)
	}

	// Leading negation followed implicitly by positive term in ModeForgiving must AND, not OR.
	qLeadNeg, err := fts.ParseQuery(
		`-alpha beta`,
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords},
	)
	if err != nil {
		t.Fatalf("-alpha beta forgiving failed: %v", err)
	}
	anLead, ok := qLeadNeg.Root.(*fts.AndNode)
	if !ok || len(anLead.Children) != 2 {
		t.Fatalf("-alpha beta root = %#v, want 2-child AndNode", qLeadNeg.Root)
	}
	if _, ok := anLead.Children[0].(*fts.NotNode); !ok {
		t.Errorf("-alpha beta child[0] = %#v, want *fts.NotNode", anLead.Children[0])
	}

	// Column-scoped negation title:-foo and title:-"foo bar".
	qColNeg, err := fts.ParseQuery(`beta AND title:-foo AND title:-"bar baz"`, opts)
	if err != nil {
		t.Fatalf("title:-foo failed: %v", err)
	}
	anColNeg := qColNeg.Root.(*fts.AndNode)
	if nn, ok := anColNeg.Children[1].(*fts.NotNode); !ok {
		t.Errorf("child[1] = %#v, want NotNode", anColNeg.Children[1])
	} else if tn, ok := nn.Child.(*fts.TermNode); !ok || tn.Column != "title" || tn.Term != "foo" {
		t.Errorf("title:-foo inner = %#v", nn.Child)
	}
	if nn, ok := anColNeg.Children[2].(*fts.NotNode); !ok {
		t.Errorf("child[2] = %#v, want NotNode", anColNeg.Children[2])
	} else if ph, ok := nn.Child.(*fts.PhraseNode); !ok || ph.Column != "title" || !slices.Equal(ph.Terms, []string{"bar", "baz"}) {
		t.Errorf("title:-\"bar baz\" inner = %#v", nn.Child)
	}

	// Unary '-' before empty/punctuation tokens must not steal the following term in ModeForgiving.
	for _, q := range []string{`-"???" foo`, `-??? foo`, `title:-"???" foo`} {
		got, err := fts.ParseQuery(q, optsForg)
		if err != nil {
			t.Fatalf("ParseQuery(%q): %v", q, err)
		}
		if tn, ok := got.Root.(*fts.TermNode); !ok || tn.Column != "" || tn.Term != "foo" {
			t.Errorf("ParseQuery(%q) = %#v, want TermNode{Column:\"\", Term:\"foo\"}", q, got.Root)
		}
	}

	// Trailing clauses after stray ')' must preserve negation with AND.
	for _, q := range []string{`-alpha) beta`, `alpha) -beta`} {
		got, err := fts.ParseQuery(q, fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords})
		if err != nil {
			t.Fatalf("ParseQuery(%q): %v", q, err)
		}
		an, ok := got.Root.(*fts.AndNode)
		if !ok || len(an.Children) != 2 {
			t.Errorf("ParseQuery(%q) = %#v, want 2-child AndNode", q, got.Root)
		}
	}
}

func assertCompilableAST(t *testing.T, n fts.QueryNode) {
	t.Helper()
	var walk func(node fts.QueryNode, underNot, parentIsAnd bool)
	walk = func(node fts.QueryNode, underNot, parentIsAnd bool) {
		if node == nil {
			return
		}
		switch x := node.(type) {
		case *fts.NotNode:
			if underNot {
				t.Fatalf("uncompilable nested *NotNode in AST: %#v", n)
			}
			if !parentIsAnd {
				t.Fatalf("uncompilable *NotNode outside *AndNode in AST: %#v", n)
			}
			walk(x.Child, true, false)
		case *fts.AndNode:
			for _, c := range x.Children {
				walk(c, underNot, !underNot)
			}
		case *fts.OrNode:
			for _, c := range x.Children {
				walk(c, underNot, false)
			}
		}
	}
	walk(n, false, false)
}

func TestParseQueryNegationColQualifiersAndBounds(t *testing.T) {
	strictOpts := fts.ParseOptions{
		Mode:           fts.ModeStrict,
		Tokenizer:      fts.TokenizerWords,
		AllowedColumns: []string{"title", "body"},
	}
	forgOpts := strictOpts
	forgOpts.Mode = fts.ModeForgiving

	// Strict mode must reject double negation (including parenthesized) and negated OR with negative branch.
	strictReject := []string{
		`--alpha`,
		`NOT NOT alpha`,
		`-NOT alpha`,
		`NOT -alpha`,
		`alpha AND NOT (-beta)`,
		`alpha AND -(-beta)`,
		`alpha AND NOT (NOT beta)`,
		`alpha AND -(gamma OR -beta)`,
		`title:--foo`,
		`title:-`,
		`title: foo`,
	}
	for _, q := range strictReject {
		if got, err := fts.ParseQuery(q, strictOpts); !errors.Is(err, fts.ErrInvalidQuery) {
			t.Errorf("strict ParseQuery(%q) = (%#v, %v), want ErrInvalidQuery", q, got.Root, err)
		}
	}

	// Forgiving mode must never emit nested *NotNode or *OrNode-with-*NotNode under negation.
	forgSafe := []string{
		`alpha AND NOT (-beta)`,
		`alpha AND -(-beta)`,
		`alpha AND NOT (NOT beta)`,
		`alpha AND -(gamma OR -beta)`,
		`title:--foo`,
		`title:-`,
		`title: foo`,
		`NOT NOT alpha`,
		`-NOT alpha`,
		`NOT -alpha`,
	}
	for _, q := range forgSafe {
		got, err := fts.ParseQuery(q, forgOpts)
		if err != nil {
			t.Errorf("forgiving ParseQuery(%q) unexpected err = %v", q, err)
			continue
		}
		assertCompilableAST(t, got.Root)
	}

	// Forgiving '-title: foo' must not leak orphaned '-' onto 'foo'.
	qOrphan, err := fts.ParseQuery(`bar -title: foo`, forgOpts)
	if err != nil {
		t.Fatalf("bar -title: foo: %v", err)
	}
	if got := collectTestTerms(qOrphan.Root); !slices.Equal(got, []string{"bar", "foo"}) {
		t.Errorf("bar -title: foo terms = %v, want [bar foo]", got)
	}
	if _, hasNot := qOrphan.Root.(*fts.NotNode); hasNot {
		t.Errorf("bar -title: foo unexpectedly produced NotNode: %#v", qOrphan.Root)
	}
	if an, ok := qOrphan.Root.(*fts.AndNode); ok {
		for _, c := range an.Children {
			if _, isNot := c.(*fts.NotNode); isNot {
				t.Errorf("bar -title: foo leaked negation onto following term: %#v", qOrphan.Root)
			}
		}
	}
	qOnlyOrphan, err := fts.ParseQuery(`-title: foo`, forgOpts)
	if err != nil {
		t.Fatalf("-title: foo: %v", err)
	}
	if tn, ok := qOnlyOrphan.Root.(*fts.TermNode); !ok || tn.Term != "foo" {
		t.Errorf("-title: foo = %#v, want TermNode(foo)", qOnlyOrphan.Root)
	}

	// Forgiving unknown column with ':' keeps chunk intact for trigrams, prefix wildcard, and negation.
	triForgOpts := fts.ParseOptions{
		Mode:           fts.ModeForgiving,
		Tokenizer:      fts.TokenizerTrigram,
		AllowedColumns: []string{"title"},
	}
	qClock, err := fts.ParseQuery(`12:30`, triForgOpts)
	if err != nil {
		t.Fatalf("trigram 12:30: %v", err)
	}
	if got := collectTestTerms(qClock.Root); !slices.Equal(got, []string{"12:", "2:3", ":30"}) {
		t.Errorf("trigram 12:30 terms = %v, want [12: 2:3 :30]", got)
	}
	qURL, err := fts.ParseQuery(`http://example.com`, triForgOpts)
	if err != nil {
		t.Fatalf("trigram URL: %v", err)
	}
	if got := collectTestTerms(qURL.Root); !slices.Contains(got, "://") {
		t.Errorf("trigram URL terms missing cross-colon '://': %v", got)
	}
	qPrefixUnknown, err := fts.ParseQuery(`unknown:val*`, forgOpts)
	if err != nil {
		t.Fatalf("unknown:val*: %v", err)
	}
	anPrefix, ok := qPrefixUnknown.Root.(*fts.AndNode)
	if !ok {
		t.Fatalf("unknown:val* root = %#v, want *fts.AndNode", qPrefixUnknown.Root)
	}
	foundValPrefix := false
	for _, c := range anPrefix.Children {
		if tn, ok := c.(*fts.TermNode); ok && tn.Term == "val" {
			if !tn.Prefix {
				t.Errorf("unknown:val* lost prefix flag on %#v", tn)
			}
			foundValPrefix = true
		}
	}
	if !foundValPrefix {
		t.Errorf("unknown:val* missing 'val' term in %#v", anPrefix.Children)
	}
	qNegUnknown, err := fts.ParseQuery(`keep -unknown:val`, forgOpts)
	if err != nil {
		t.Fatalf("keep -unknown:val: %v", err)
	}
	if an, ok := qNegUnknown.Root.(*fts.AndNode); !ok || len(an.Children) != 2 {
		t.Errorf("keep -unknown:val = %#v, want 2-child AndNode(keep, NOT unknown:val)", qNegUnknown.Root)
	} else if _, isNot := an.Children[1].(*fts.NotNode); !isNot {
		t.Errorf("keep -unknown:val child[1] = %#v, want *fts.NotNode", an.Children[1])
	}

	// Query exceeding MaxQueryBytes (1 MiB) is rejected.
	oversized := strings.Repeat("a", (1<<20)+1)
	if _, err := fts.ParseQuery(oversized, strictOpts); !errors.Is(err, fts.ErrInvalidQuery) {
		t.Errorf("oversized query err = %v, want ErrInvalidQuery", err)
	}

	// Flat 20,000-term queries parse cleanly in linear time (well under 1s).
	many := strings.Repeat("a ", 20000)
	if _, err := fts.ParseQuery(
		many,
		fts.ParseOptions{Mode: fts.ModeForgiving, Tokenizer: fts.TokenizerWords},
	); err != nil {
		t.Fatalf("20k-term forgiving query: %v", err)
	}
	manyOr := strings.TrimSuffix(strings.Repeat("a OR ", 20000), " OR ")
	if _, err := fts.ParseQuery(
		manyOr,
		fts.ParseOptions{Mode: fts.ModeStrict, Tokenizer: fts.TokenizerWords},
	); err != nil {
		t.Fatalf("20k-term strict OR query: %v", err)
	}
}
