package fts

import (
	"fmt"
	"regexp/syntax"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxExactStrings      = 16
	maxRepeatExpand      = 8
	maxExactStringBytes  = 256
	maxPrefixSuffixBytes = 256
	maxExtractSteps      = 4096
)

type trigramExtractor struct {
	steps      int
	overBudget bool
}

func (ex *trigramExtractor) charge() bool {
	if ex.overBudget {
		return false
	}
	ex.steps++
	if ex.steps > maxExtractSteps {
		ex.overBudget = true
		return false
	}
	return true
}

func truncPrefixBytes(s string) string {
	if len(s) <= maxPrefixSuffixBytes {
		return s
	}
	cut := maxPrefixSuffixBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncSuffixBytes(s string) string {
	if len(s) <= maxPrefixSuffixBytes {
		return s
	}
	start := len(s) - maxPrefixSuffixBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func exactWithinCap(s string) bool {
	return len(s) <= maxExactStringBytes
}

// ExtractMandatoryTrigrams extracts a sorted, deduplicated slice of lowercased 3-rune
// trigrams that must appear in every string matching pattern.
// When accelerable is false (e.g., patterns shorter than 3 runes or unaccelerable regexes),
// callers must fall back to scanning without trigram pruning.
func ExtractMandatoryTrigrams(pattern string, isRegex bool) (trigrams []string, accelerable bool, err error) {
	if !utf8.ValidString(pattern) {
		return nil, false, ErrInvalidUTF8
	}
	if !isRegex {
		out := sortedTrigramsValid(pattern)
		if len(out) == 0 {
			return nil, false, nil
		}
		return out, true, nil
	}

	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrInvalidRegex, err)
	}
	var ex trigramExtractor
	info := ex.analyzeRegex(re)
	if ex.overBudget || info.noMatch || len(info.must) == 0 {
		return nil, false, nil
	}
	out := make([]string, 0, len(info.must))
	for tri := range info.must {
		out = append(out, tri)
	}
	slices.Sort(out)
	return out, true, nil
}

type reInfo struct {
	must    map[string]struct{}
	prefix  string
	suffix  string
	exact   []string
	noMatch bool
}

func (ex *trigramExtractor) analyzeRegex(re *syntax.Regexp) reInfo {
	if re == nil || !ex.charge() {
		return reInfo{}
	}
	switch re.Op {
	case syntax.OpNoMatch:
		return reInfo{noMatch: true}
	case syntax.OpEmptyMatch,
		syntax.OpBeginLine,
		syntax.OpEndLine,
		syntax.OpBeginText,
		syntax.OpEndText,
		syntax.OpWordBoundary,
		syntax.OpNoWordBoundary:
		return reInfo{exact: []string{""}}
	case syntax.OpLiteral:
		return analyzeLiteral(re.Rune, re.Flags&syntax.FoldCase != 0)
	case syntax.OpCapture:
		if len(re.Sub) == 0 {
			return reInfo{}
		}
		return ex.analyzeRegex(re.Sub[0])
	case syntax.OpConcat:
		return ex.analyzeConcat(re.Sub)
	case syntax.OpAlternate:
		return ex.analyzeAlternate(re.Sub)
	case syntax.OpPlus:
		if len(re.Sub) == 0 {
			return reInfo{}
		}
		sub := ex.analyzeRegex(re.Sub[0])
		if sub.noMatch {
			return reInfo{noMatch: true}
		}
		return reInfo{
			must:   sub.must,
			prefix: sub.prefix,
			suffix: sub.suffix,
		}
	case syntax.OpRepeat:
		return ex.analyzeRepeat(re)
	default:
		// OpCharClass, OpAnyChar, OpAnyCharNotNL, OpStar, OpQuest.
		return reInfo{}
	}
}

func isUniqueLowerFold(r rune) bool {
	want := unicode.ToLower(r)
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if unicode.ToLower(f) != want {
			return false
		}
	}
	return true
}

func analyzeLiteral(runes []rune, foldCase bool) reInfo {
	if !foldCase {
		s := lowerRunes(runes)
		var exact []string
		if exactWithinCap(s) {
			exact = []string{s}
		}
		return reInfo{
			must:   stringTrigramSet(s),
			prefix: truncPrefixBytes(s),
			suffix: truncSuffixBytes(s),
			exact:  exact,
		}
	}

	var must map[string]struct{}
	var prefix, suffix string
	var run []rune
	allSafe := true
	atStart := true

	for _, r := range runes {
		if isUniqueLowerFold(r) {
			run = append(run, r)
			continue
		}
		allSafe = false
		if len(run) > 0 {
			s := lowerRunes(run)
			if atStart {
				prefix = s
			}
			must = unionMaps(must, stringTrigramSet(s))
			run = run[:0]
		}
		atStart = false
	}

	if allSafe {
		s := lowerRunes(run)
		var exact []string
		if exactWithinCap(s) {
			exact = []string{s}
		}
		return reInfo{
			must:   stringTrigramSet(s),
			prefix: truncPrefixBytes(s),
			suffix: truncSuffixBytes(s),
			exact:  exact,
		}
	}
	if len(run) > 0 {
		s := lowerRunes(run)
		suffix = truncSuffixBytes(s)
		must = unionMaps(must, stringTrigramSet(s))
	}
	return reInfo{must: must, prefix: truncPrefixBytes(prefix), suffix: suffix}
}

func lowerRunes(runes []rune) string {
	var b strings.Builder
	b.Grow(len(runes))
	for _, r := range runes {
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func (ex *trigramExtractor) analyzeConcat(subs []*syntax.Regexp) reInfo {
	infos := make([]reInfo, len(subs))
	for i, s := range subs {
		infos[i] = ex.analyzeRegex(s)
		if ex.overBudget {
			return reInfo{}
		}
		if infos[i].noMatch {
			return reInfo{noMatch: true}
		}
	}
	return ex.concatInfos(infos)
}

func (ex *trigramExtractor) concatInfos(infos []reInfo) reInfo {
	if len(infos) == 0 {
		return reInfo{exact: []string{""}}
	}
	cur := infos[0]
	if cur.noMatch {
		return reInfo{noMatch: true}
	}
	cur.must = cloneMap(cur.must)
	for _, next := range infos[1:] {
		if !ex.charge() {
			return reInfo{}
		}
		if next.noMatch {
			return reInfo{noMatch: true}
		}
		ex.concatInto(&cur, next)
		if ex.overBudget {
			return reInfo{}
		}
	}
	return cur
}

func (ex *trigramExtractor) concatInto(dst *reInfo, b reInfo) {
	dst.must = unionMaps(dst.must, b.must)

	var exact []string
	exactOK := false
	if dst.exact != nil && b.exact != nil && len(dst.exact)*len(b.exact) <= maxExactStrings {
		exact, exactOK = ex.cartesianConcatBounded(dst.exact, b.exact)
		if exactOK {
			dst.must = unionMaps(dst.must, trigramIntersection(exact))
		}
	}
	singleExactComputed := len(dst.exact) == 1 && len(b.exact) == 1 && exactOK
	if !singleExactComputed && !ex.overBudget && dst.suffix != "" && b.prefix != "" {
		dst.must = unionMaps(dst.must, stringTrigramSet(dst.suffix+b.prefix))
	}

	prefix := dst.prefix
	if len(dst.exact) == 1 {
		prefix = truncPrefixBytes(dst.exact[0] + b.prefix)
	}
	suffix := b.suffix
	if len(b.exact) == 1 {
		suffix = truncSuffixBytes(dst.suffix + b.exact[0])
	}

	dst.prefix = prefix
	dst.suffix = suffix
	dst.exact = exact
}

func (ex *trigramExtractor) analyzeAlternate(subs []*syntax.Regexp) reInfo {
	var branches []reInfo
	for _, s := range subs {
		b := ex.analyzeRegex(s)
		if ex.overBudget {
			return reInfo{}
		}
		if !b.noMatch {
			branches = append(branches, b)
		}
	}
	if len(branches) == 0 {
		return reInfo{noMatch: true}
	}
	return unionBranches(branches)
}

func unionBranches(branches []reInfo) reInfo {
	must := cloneMap(branches[0].must)
	prefix := branches[0].prefix
	suffix := branches[0].suffix
	for _, b := range branches[1:] {
		must = intersectMaps(must, b.must)
		prefix = commonRunePrefix(prefix, b.prefix)
		suffix = commonRuneSuffix(suffix, b.suffix)
	}

	allExact := true
	totalExact := 0
	for _, b := range branches {
		if b.exact == nil {
			allExact = false
			break
		}
		totalExact += len(b.exact)
		if totalExact > maxExactStrings {
			allExact = false
			break
		}
	}
	if !allExact {
		return reInfo{must: must, prefix: prefix, suffix: suffix}
	}

	seen := make(map[string]struct{}, totalExact)
	exact := make([]string, 0, totalExact)
	for _, b := range branches {
		for _, s := range b.exact {
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				exact = append(exact, s)
			}
		}
	}
	return reInfo{must: must, prefix: prefix, suffix: suffix, exact: exact}
}

func commonRunePrefix(a, b string) string {
	i := 0
	for i < len(a) && i < len(b) {
		ra, sa := utf8.DecodeRuneInString(a[i:])
		rb, sb := utf8.DecodeRuneInString(b[i:])
		if ra != rb || sa != sb {
			break
		}
		i += sa
	}
	return a[:i]
}

func commonRuneSuffix(a, b string) string {
	ia, ib := len(a), len(b)
	for ia > 0 && ib > 0 {
		ra, sa := utf8.DecodeLastRuneInString(a[:ia])
		rb, sb := utf8.DecodeLastRuneInString(b[:ib])
		if ra != rb || sa != sb {
			break
		}
		ia -= sa
		ib -= sb
	}
	return a[ia:]
}

func (ex *trigramExtractor) analyzeRepeat(re *syntax.Regexp) reInfo {
	if len(re.Sub) == 0 {
		return reInfo{}
	}
	sub := ex.analyzeRegex(re.Sub[0])
	if ex.overBudget {
		return reInfo{}
	}
	if re.Min == 0 {
		if re.Max >= 1 && re.Max <= maxRepeatExpand && sub.exact != nil && !sub.noMatch {
			return ex.expandExactRepeat(sub, 0, re.Max)
		}
		return reInfo{}
	}
	if sub.noMatch {
		return reInfo{noMatch: true}
	}
	if re.Max >= re.Min && re.Max <= maxRepeatExpand && sub.exact != nil {
		return ex.expandExactRepeat(sub, re.Min, re.Max)
	}

	reps := min(re.Min, maxRepeatExpand)
	copies := make([]reInfo, reps)
	for i := range copies {
		copies[i] = sub
	}
	res := ex.concatInfos(copies)
	if ex.overBudget {
		return reInfo{}
	}
	if re.Max != re.Min || re.Min > maxRepeatExpand {
		res.exact = nil
		if re.Max != re.Min {
			res.suffix = sub.suffix
		}
	}
	return res
}

func (ex *trigramExtractor) expandExactRepeat(sub reInfo, minRep, maxRep int) reInfo {
	branches := make([]reInfo, 0, maxRep-minRep+1)
	cur := reInfo{exact: []string{""}}
	for k := 0; k <= maxRep; k++ {
		if !ex.charge() {
			return reInfo{}
		}
		if k >= minRep {
			branches = append(branches, cur)
		}
		if k == maxRep {
			break
		}
		next := cur
		next.must = cloneMap(cur.must)
		ex.concatInto(&next, sub)
		if ex.overBudget {
			return reInfo{}
		}
		if next.exact == nil {
			if minRep == 0 {
				return reInfo{}
			}
			copies := make([]reInfo, minRep)
			for i := range copies {
				copies[i] = sub
			}
			res := ex.concatInfos(copies)
			if ex.overBudget {
				return reInfo{}
			}
			res.exact = nil
			res.suffix = sub.suffix
			return res
		}
		cur = next
	}
	return unionBranches(branches)
}

func (ex *trigramExtractor) cartesianConcatBounded(a, b []string) ([]string, bool) {
	out := make([]string, 0, len(a)*len(b))
	seen := make(map[string]struct{}, len(a)*len(b))
	for _, sa := range a {
		for _, sb := range b {
			if !ex.charge() || len(sa)+len(sb) > maxExactStringBytes {
				return nil, false
			}
			s := sa + sb
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out, true
}

func stringTrigramSet(s string) map[string]struct{} {
	return addStringTrigrams(nil, s)
}

func trigramIntersection(strs []string) map[string]struct{} {
	if len(strs) == 0 {
		return nil
	}
	cur := stringTrigramSet(strs[0])
	for _, s := range strs[1:] {
		if len(cur) == 0 {
			return nil
		}
		cur = intersectMaps(cur, stringTrigramSet(s))
	}
	return cur
}

func cloneMap(m map[string]struct{}) map[string]struct{} {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]struct{}, len(m))
	for k := range m {
		out[k] = struct{}{}
	}
	return out
}

func unionMaps(dst, src map[string]struct{}) map[string]struct{} {
	if len(src) == 0 {
		return dst
	}
	if dst == nil {
		dst = make(map[string]struct{}, len(src))
	}
	for k := range src {
		dst[k] = struct{}{}
	}
	return dst
}

func intersectMaps(a, b map[string]struct{}) map[string]struct{} {
	if len(a) == 0 || len(b) == 0 {
		return nil
	}
	out := make(map[string]struct{}, min(len(a), len(b)))
	for k := range a {
		if _, ok := b[k]; ok {
			out[k] = struct{}{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
