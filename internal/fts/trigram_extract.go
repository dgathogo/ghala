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
	maxExactStrings = 16
	maxRepeatExpand = 8
)

// ExtractMandatoryTrigrams extracts a sorted, deduplicated slice of lowercased 3-rune
// trigrams that must appear in every string matching pattern.
// When accelerable is false (e.g., patterns shorter than 3 runes or unaccelerable regexes),
// callers must fall back to scanning without trigram pruning.
func ExtractMandatoryTrigrams(pattern string, isRegex bool) (trigrams []string, accelerable bool, err error) {
	if !utf8.ValidString(pattern) {
		return nil, false, ErrInvalidUTF8
	}
	if !isRegex {
		ft, err := TokenizeTrigrams(pattern)
		if err != nil {
			return nil, false, err
		}
		if len(ft.Terms) == 0 {
			return nil, false, nil
		}
		out := make([]string, len(ft.Terms))
		for i, tf := range ft.Terms {
			out[i] = tf.Term
		}
		return out, true, nil
	}

	re, err := syntax.Parse(pattern, syntax.Perl)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrInvalidRegex, err)
	}
	info := analyzeRegex(re)
	if info.noMatch || len(info.must) == 0 {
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

func analyzeRegex(re *syntax.Regexp) reInfo {
	if re == nil {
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
		return analyzeRegex(re.Sub[0])
	case syntax.OpConcat:
		return analyzeConcat(re.Sub)
	case syntax.OpAlternate:
		return analyzeAlternate(re.Sub)
	case syntax.OpPlus:
		if len(re.Sub) == 0 {
			return reInfo{}
		}
		sub := analyzeRegex(re.Sub[0])
		if sub.noMatch {
			return reInfo{noMatch: true}
		}
		return reInfo{
			must:   sub.must,
			prefix: sub.prefix,
			suffix: sub.suffix,
		}
	case syntax.OpRepeat:
		return analyzeRepeat(re)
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
		return reInfo{
			must:   stringTrigramSet(s),
			prefix: s,
			suffix: s,
			exact:  []string{s},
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
		return reInfo{
			must:   stringTrigramSet(s),
			prefix: s,
			suffix: s,
			exact:  []string{s},
		}
	}
	if len(run) > 0 {
		s := lowerRunes(run)
		suffix = s
		must = unionMaps(must, stringTrigramSet(s))
	}
	return reInfo{must: must, prefix: prefix, suffix: suffix}
}

func lowerRunes(runes []rune) string {
	var b strings.Builder
	b.Grow(len(runes))
	for _, r := range runes {
		b.WriteRune(unicode.ToLower(r))
	}
	return b.String()
}

func analyzeConcat(subs []*syntax.Regexp) reInfo {
	infos := make([]reInfo, len(subs))
	for i, s := range subs {
		infos[i] = analyzeRegex(s)
		if infos[i].noMatch {
			return reInfo{noMatch: true}
		}
	}
	return concatInfos(infos)
}

func concatInfos(infos []reInfo) reInfo {
	if len(infos) == 0 {
		return reInfo{exact: []string{""}}
	}
	cur := infos[0]
	if cur.noMatch {
		return reInfo{noMatch: true}
	}
	for _, next := range infos[1:] {
		if next.noMatch {
			return reInfo{noMatch: true}
		}
		cur = concatPair(cur, next)
	}
	return cur
}

func concatPair(a, b reInfo) reInfo {
	must := unionMaps(cloneMap(a.must), b.must)
	if a.suffix != "" && b.prefix != "" {
		must = unionMaps(must, stringTrigramSet(a.suffix+b.prefix))
	}

	prefix := a.prefix
	if len(a.exact) == 1 {
		prefix = a.exact[0] + b.prefix
	}
	suffix := b.suffix
	if len(b.exact) == 1 {
		suffix = a.suffix + b.exact[0]
	}

	var exact []string
	if a.exact != nil && b.exact != nil && len(a.exact)*len(b.exact) <= maxExactStrings {
		exact = cartesianConcat(a.exact, b.exact)
		must = unionMaps(must, trigramIntersection(exact))
	}

	return reInfo{
		must:   must,
		prefix: prefix,
		suffix: suffix,
		exact:  exact,
	}
}

func analyzeAlternate(subs []*syntax.Regexp) reInfo {
	var branches []reInfo
	for _, s := range subs {
		b := analyzeRegex(s)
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

func analyzeRepeat(re *syntax.Regexp) reInfo {
	if len(re.Sub) == 0 {
		return reInfo{}
	}
	sub := analyzeRegex(re.Sub[0])
	if re.Min == 0 {
		if re.Max >= 1 && re.Max <= maxRepeatExpand && sub.exact != nil && !sub.noMatch {
			return expandExactRepeat(sub, 0, re.Max)
		}
		return reInfo{}
	}
	if sub.noMatch {
		return reInfo{noMatch: true}
	}
	if re.Max >= re.Min && re.Max <= maxRepeatExpand && sub.exact != nil {
		return expandExactRepeat(sub, re.Min, re.Max)
	}

	reps := min(re.Min, maxRepeatExpand)
	copies := make([]reInfo, reps)
	for i := range copies {
		copies[i] = sub
	}
	res := concatInfos(copies)
	if re.Max != re.Min || re.Min > maxRepeatExpand {
		res.exact = nil
		if re.Max != re.Min {
			res.suffix = sub.suffix
		}
	}
	return res
}

func expandExactRepeat(sub reInfo, minRep, maxRep int) reInfo {
	branches := make([]reInfo, 0, maxRep-minRep+1)
	cur := reInfo{exact: []string{""}}
	for k := 0; k <= maxRep; k++ {
		if k >= minRep {
			branches = append(branches, cur)
		}
		if k == maxRep {
			break
		}
		next := concatPair(cur, sub)
		if next.exact == nil {
			if minRep == 0 {
				return reInfo{}
			}
			copies := make([]reInfo, minRep)
			for i := range copies {
				copies[i] = sub
			}
			res := concatInfos(copies)
			res.exact = nil
			res.suffix = sub.suffix
			return res
		}
		cur = next
	}
	return unionBranches(branches)
}

func cartesianConcat(a, b []string) []string {
	out := make([]string, 0, len(a)*len(b))
	seen := make(map[string]struct{}, len(a)*len(b))
	for _, sa := range a {
		for _, sb := range b {
			s := sa + sb
			if _, ok := seen[s]; !ok {
				seen[s] = struct{}{}
				out = append(out, s)
			}
		}
	}
	return out
}

func stringTrigramSet(s string) map[string]struct{} {
	ft, err := TokenizeTrigrams(s)
	if err != nil || len(ft.Freqs) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(ft.Freqs))
	for tri := range ft.Freqs {
		set[tri] = struct{}{}
	}
	return set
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
