package plan

import (
	"slices"
	"unicode/utf8"

	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/prql/token"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func buildExprKeyBound(
	conjuncts []ir.Expr,
	key resolvedIndexKey,
	folder ConstantFolder,
) (*colBoundState, int) {
	bs := &colBoundState{
		colIdx:            key.colIdx,
		colName:           key.name,
		recType:           key.recType,
		nullable:          key.nullable,
		isDynamic:         key.isDynamic,
		lowerParamConjIdx: -1,
		upperParamConjIdx: -1,
		appliedParts:      make(map[int]int),
		requiredParts:     make(map[int]int),
	}
	for ci, conj := range conjuncts {
		atoms := extractComparisonsForKey(ci, conj, key, folder)
		for _, atom := range atoms {
			if key.isDynamic {
				if atom.op == valcmp.OpNeq {
					if atom.hasVal && atom.rhsVal.IsNull() {
						bs.empty = true
					}
					continue
				}
				if atom.isParam {
					if p, ok := atom.rhs.(*ir.Param); ok && p.Type != ir.TypeUnknown {
						if pt, ok := prqlTypeToRecordType(p.Type); ok && pt.KeyOrderable() {
							if bs.recType == record.TypeNull {
								bs.recType = pt
							} else if !boundFamilyMatch(bs.recType, pt) {
								continue
							} else if bs.recType != pt {
								bs.recType = record.TypeFloat
							}
						}
					}
					atom.subsumable = false
				} else if atom.hasVal {
					if atom.rhsVal.IsNull() {
						bs.empty = true
						return nil, ci
					}
					vt := atom.rhsVal.Type()
					if !vt.KeyOrderable() {
						continue
					}
					if bs.recType == record.TypeNull {
						bs.recType = vt
					} else if !boundFamilyMatch(bs.recType, vt) {
						continue
					} else if bs.recType != vt {
						bs.recType = record.TypeFloat
					}
					atom.subsumable = false
				}
			}
			if atom.conjIdx >= 0 && atom.groupParts > 0 {
				bs.requiredParts[atom.conjIdx] = atom.groupParts
			}
			applyComparisonToBound(bs, atom)
			if bs.empty {
				return nil, ci
			}
		}
	}
	if !bs.lower.IsSet && !bs.upper.IsSet {
		return nil, -1
	}
	return bs, -1
}

type cmpTarget struct {
	colIdx         int
	enumID         int
	canStartsWith  bool
	staticSubsumes bool
	paramSubsumes  bool
}

func keyCmpTarget(key resolvedIndexKey) cmpTarget {
	return cmpTarget{
		colIdx:         key.colIdx,
		enumID:         key.enumID,
		canStartsWith:  !key.isDynamic && key.recType == record.TypeText,
		staticSubsumes: !key.isDynamic,
		paramSubsumes:  false,
	}
}

func metaCmpTarget(colIdx int, metas []colMeta) (cmpTarget, bool) {
	if colIdx < 0 || colIdx >= len(metas) {
		return cmpTarget{}, false
	}
	rt, ok := prqlTypeToRecordType(metas[colIdx].typ)
	return cmpTarget{
		colIdx:         colIdx,
		enumID:         metas[colIdx].enumID,
		canStartsWith:  ok && rt == record.TypeText,
		staticSubsumes: true,
		paramSubsumes:  true,
	}, true
}

func extractComparisonsForKey(
	conjIdx int,
	e ir.Expr,
	key resolvedIndexKey,
	folder ConstantFolder,
) []predComparison {
	tgt := keyCmpTarget(key)
	return extractComparisonsWith(conjIdx, e, folder, func(side ir.Expr) (cmpTarget, bool) {
		if !exprEqual(side, key.expr) {
			return cmpTarget{}, false
		}
		return tgt, true
	})
}

func extractComparisons(conjIdx int, e ir.Expr, metas []colMeta, folder ConstantFolder) []predComparison {
	return extractComparisonsWith(conjIdx, e, folder, func(side ir.Expr) (cmpTarget, bool) {
		ref, ok := side.(*ir.ColumnRef)
		if !ok || len(ref.Path) != 0 {
			return cmpTarget{}, false
		}
		return metaCmpTarget(ref.Index, metas)
	})
}

func extractComparisonsWith(
	conjIdx int,
	e ir.Expr,
	folder ConstantFolder,
	match func(ir.Expr) (cmpTarget, bool),
) []predComparison {
	if e == nil {
		return nil
	}
	switch ex := e.(type) {
	case *ir.Binary:
		op, isCmp := tokenToCompareOp(ex.Op)
		if !isCmp {
			return nil
		}
		return makeComparisonPair(conjIdx, op, ex.Left, ex.Right, folder, 1, match)
	case *ir.Call:
		if tok, ok := ir.StdBinaryOp(ex.Func); ok && len(ex.Args) == 2 {
			if op, isCmp := tokenToCompareOp(tok); isCmp {
				return makeComparisonPair(conjIdx, op, ex.Args[0].Value, ex.Args[1].Value, folder, 1, match)
			}
		}
		if ex.Func == "std.text.starts_with" && len(ex.Args) == 2 {
			if tgt, ok := match(ex.Args[1].Value); ok && tgt.canStartsWith {
				return extractStartsWithAtoms(conjIdx, tgt.colIdx, ex.Args[0].Value, folder)
			}
		}
		if ex.Func == "std.in" && len(ex.Args) == 2 {
			if rng, ok := ex.Args[0].Value.(*ir.Range); ok {
				if tgt, ok := match(ex.Args[1].Value); ok {
					var parts []predComparison
					reqParts := 0
					if rng.Start != nil {
						reqParts++
						if cmp, ok := buildSingleComparison(conjIdx, tgt, valcmp.OpGte, rng.Start, folder, 0); ok {
							parts = append(parts, cmp)
						}
					}
					if rng.End != nil {
						reqParts++
						if cmp, ok := buildSingleComparison(conjIdx, tgt, valcmp.OpLte, rng.End, folder, 0); ok {
							parts = append(parts, cmp)
						}
					}
					allStatic := reqParts > 0 && len(parts) == reqParts
					for _, p := range parts {
						if p.isParam || !p.hasVal {
							allStatic = false
							break
						}
					}
					for i := range parts {
						parts[i].groupParts = reqParts
						parts[i].subsumable = allStatic && tgt.staticSubsumes
					}
					return parts
				}
			}
		}
	}
	return nil
}

func buildColumnBounds(
	conjuncts []ir.Expr,
	metas []colMeta,
	folder ConstantFolder,
) (map[int]*colBoundState, int) {
	bounds := make(map[int]*colBoundState)
	for ci, conj := range conjuncts {
		atoms := extractComparisons(ci, conj, metas, folder)
		for _, atom := range atoms {
			if atom.colIdx < 0 || atom.colIdx >= len(metas) {
				continue
			}
			recType, ok := prqlTypeToRecordType(metas[atom.colIdx].typ)
			if !ok || !recType.KeyOrderable() {
				continue
			}
			bs := bounds[atom.colIdx]
			if bs == nil {
				bs = &colBoundState{
					colIdx:            atom.colIdx,
					colName:           metas[atom.colIdx].name,
					recType:           recType,
					nullable:          metas[atom.colIdx].nullable,
					lowerParamConjIdx: -1,
					upperParamConjIdx: -1,
					appliedParts:      make(map[int]int),
					requiredParts:     make(map[int]int),
				}
				bounds[atom.colIdx] = bs
			}
			if atom.conjIdx >= 0 && atom.groupParts > 0 {
				bs.requiredParts[atom.conjIdx] = atom.groupParts
			}
			applyComparisonToBound(bs, atom)
			if bs.empty {
				return nil, ci
			}
		}
	}
	return bounds, -1
}

func nextUTF8Prefix(prefix string) (string, bool) {
	end := len(prefix)
	for end > 0 {
		r, size := utf8.DecodeLastRuneInString(prefix[:end])
		if r == utf8.RuneError && size <= 1 {
			return "", false
		}
		if r < utf8.MaxRune {
			next := r + 1
			if next >= 0xD800 && next <= 0xDFFF {
				next = 0xE000
			}
			return prefix[:end-size] + string(next), true
		}
		end -= size
	}
	return "", false
}

func extractStartsWithAtoms(
	conjIdx, colIdx int,
	prefixExpr ir.Expr,
	folder ConstantFolder,
) []predComparison {
	val, ok, err := exprToRecordValue(prefixExpr, folder)
	if err != nil || !ok || val.IsNull() || val.Type() != record.TypeText {
		return nil
	}
	prefix := val.Text()
	if len(prefix) == 0 || !utf8.ValidString(prefix) {
		return nil
	}
	lo := predComparison{
		conjIdx: conjIdx,
		colIdx:  colIdx,
		op:      valcmp.OpGte,
		rhsVal:  val,
		hasVal:  true,
	}
	if upper, hasUpper := nextUTF8Prefix(prefix); hasUpper {
		lo.subsumable = true
		lo.groupParts = 2
		hi := predComparison{
			conjIdx:    conjIdx,
			colIdx:     colIdx,
			op:         valcmp.OpLt,
			rhsVal:     record.TextValue(upper),
			hasVal:     true,
			subsumable: true,
			groupParts: 2,
		}
		return []predComparison{lo, hi}
	}
	lo.groupParts = 1
	lo.subsumable = false
	return []predComparison{lo}
}

func makeComparisonPair(
	conjIdx int,
	op valcmp.CompareOp,
	left, right ir.Expr,
	folder ConstantFolder,
	groupParts int,
	match func(ir.Expr) (cmpTarget, bool),
) []predComparison {
	if tgt, ok := match(left); ok {
		if cmp, ok := buildSingleComparison(conjIdx, tgt, op, right, folder, groupParts); ok {
			return []predComparison{cmp}
		}
	}
	if tgt, ok := match(right); ok {
		if cmp, ok := buildSingleComparison(conjIdx, tgt, flipCompareOp(op), left, folder, groupParts); ok {
			return []predComparison{cmp}
		}
	}
	return nil
}

func buildSingleComparison(
	conjIdx int,
	tgt cmpTarget,
	op valcmp.CompareOp,
	rhs ir.Expr,
	folder ConstantFolder,
	groupParts int,
) (predComparison, bool) {
	if _, isParam := rhs.(*ir.Param); isParam {
		return predComparison{
			conjIdx:    conjIdx,
			colIdx:     tgt.colIdx,
			op:         op,
			rhs:        rhs,
			isParam:    true,
			subsumable: tgt.paramSubsumes && groupParts == 1,
			groupParts: groupParts,
			enumID:     tgt.enumID,
		}, true
	}
	if val, ok, err := exprToRecordValue(rhs, folder); err == nil && ok {
		return predComparison{
			conjIdx:    conjIdx,
			colIdx:     tgt.colIdx,
			op:         op,
			rhs:        rhs,
			rhsVal:     val,
			hasVal:     true,
			subsumable: tgt.staticSubsumes,
			groupParts: groupParts,
			enumID:     tgt.enumID,
		}, true
	}
	return predComparison{}, false
}

func tokenToCompareOp(tok token.Type) (valcmp.CompareOp, bool) {
	switch tok {
	case token.TokenEq:
		return valcmp.OpEq, true
	case token.TokenNeq:
		return valcmp.OpNeq, true
	case token.TokenLt:
		return valcmp.OpLt, true
	case token.TokenLte:
		return valcmp.OpLte, true
	case token.TokenGt:
		return valcmp.OpGt, true
	case token.TokenGte:
		return valcmp.OpGte, true
	default:
		return 0, false
	}
}

func flipCompareOp(op valcmp.CompareOp) valcmp.CompareOp {
	switch op {
	case valcmp.OpLt:
		return valcmp.OpGt
	case valcmp.OpLte:
		return valcmp.OpGte
	case valcmp.OpGt:
		return valcmp.OpLt
	case valcmp.OpGte:
		return valcmp.OpLte
	default:
		return op
	}
}

func applyComparisonToBound(bs *colBoundState, cmp predComparison) {
	if cmp.op == valcmp.OpNeq {
		if cmp.hasVal && cmp.rhsVal.IsNull() {
			bs.empty = true
		}
		return
	}
	if cmp.isParam {
		applyParamBound(bs, cmp)
		return
	}
	if !cmp.hasVal {
		return
	}
	if cmp.rhsVal.IsNull() {
		// Any SQL comparison (=, <, <=, >, >=) against NULL yields UNKNOWN -> empty filter.
		bs.empty = true
		return
	}

	if !bs.isDynamic && bs.recType == record.TypeInt {
		nb, err := valcmp.NarrowNumericBound(cmp.op, cmp.rhsVal)
		if err != nil {
			return
		}
		switch nb.Kind {
		case valcmp.BoundEmpty:
			bs.empty = true
		case valcmp.BoundAll:
			return
		case valcmp.BoundExact:
			v := record.IntValue(*nb.Lower)
			okL := tightenStaticBound(bs, true, v, true, cmp.conjIdx, cmp.subsumable)
			okU := tightenStaticBound(bs, false, v, true, cmp.conjIdx, false)
			if cmp.subsumable && (okL || okU) && cmp.conjIdx >= 0 {
				bs.appliedParts[cmp.conjIdx]++
			}
		case valcmp.BoundRange:
			applied := false
			if nb.Lower != nil {
				if tightenStaticBound(
					bs,
					true,
					record.IntValue(*nb.Lower),
					nb.LowerInclusive,
					cmp.conjIdx,
					cmp.subsumable,
				) {
					applied = true
				}
			}
			if nb.Upper != nil {
				if tightenStaticBound(
					bs,
					false,
					record.IntValue(*nb.Upper),
					nb.UpperInclusive,
					cmp.conjIdx,
					cmp.subsumable,
				) {
					applied = true
				}
			}
			if cmp.subsumable && applied && cmp.conjIdx >= 0 {
				bs.appliedParts[cmp.conjIdx]++
			}
		}
		checkStaticBoundConsistency(bs)
		return
	}

	val := cmp.rhsVal
	if bs.isDynamic {
		if !boundFamilyMatch(bs.recType, val.Type()) {
			return
		}
	} else {
		if bs.recType == record.TypeFloat && val.Type() == record.TypeInt {
			i := val.Int64()
			f := float64(i)
			if f >= -0x1p63 && f < 0x1p63 && int64(f) == i {
				val = record.FloatValue(f)
			} else if cmp.op == valcmp.OpEq {
				bs.empty = true
				return
			} else {
				// Outside exact float64 integers: do not risk rounding drift.
				return
			}
		}
		if val.Type() != bs.recType {
			return
		}
	}

	switch cmp.op {
	case valcmp.OpEq:
		okL := tightenStaticBound(bs, true, val, true, cmp.conjIdx, cmp.subsumable)
		okU := tightenStaticBound(bs, false, val, true, cmp.conjIdx, false)
		if cmp.subsumable && (okL || okU) && cmp.conjIdx >= 0 {
			bs.appliedParts[cmp.conjIdx]++
		}
	case valcmp.OpGt, valcmp.OpGte:
		if tightenStaticBound(bs, true, val, cmp.op == valcmp.OpGte, cmp.conjIdx, cmp.subsumable) && cmp.subsumable &&
			cmp.conjIdx >= 0 {
			bs.appliedParts[cmp.conjIdx]++
		}
	case valcmp.OpLt, valcmp.OpLte:
		if tightenStaticBound(bs, false, val, cmp.op == valcmp.OpLte, cmp.conjIdx, cmp.subsumable) && cmp.subsumable &&
			cmp.conjIdx >= 0 {
			bs.appliedParts[cmp.conjIdx]++
		}
	}
	checkStaticBoundConsistency(bs)
}

func applyParamBound(bs *colBoundState, cmp predComparison) {
	// Retain residual filters for float widening, enums (EnumID validation), dynamic keys,
	// multi-part predicates, and secondary same-column predicates that do not win the bound slot.
	canSubsume := cmp.subsumable && cmp.conjIdx >= 0 &&
		!bs.isDynamic && bs.recType != record.TypeFloat && bs.recType != record.TypeEnum
	switch cmp.op {
	case valcmp.OpEq:
		if !bs.lower.IsSet && !bs.upper.IsSet {
			bs.lower = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
			bs.upper = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
			bs.isExact = true
			if canSubsume {
				bs.lowerParamConjIdx = cmp.conjIdx
				bs.upperParamConjIdx = cmp.conjIdx
				bs.requiredParts[cmp.conjIdx] = 2
			}
		} else {
			if !bs.lower.IsSet {
				bs.lower = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
				bs.isExact = false
			}
			if !bs.upper.IsSet {
				bs.upper = BoundEndpoint{Expr: cmp.rhs, Inclusive: true, IsSet: true}
				bs.isExact = false
			}
		}
	case valcmp.OpGt, valcmp.OpGte:
		if !bs.lower.IsSet {
			bs.lower = BoundEndpoint{Expr: cmp.rhs, Inclusive: cmp.op == valcmp.OpGte, IsSet: true}
			bs.isExact = false
			if canSubsume {
				bs.lowerParamConjIdx = cmp.conjIdx
				bs.requiredParts[cmp.conjIdx] = 1
			}
		}
	case valcmp.OpLt, valcmp.OpLte:
		if !bs.upper.IsSet {
			bs.upper = BoundEndpoint{Expr: cmp.rhs, Inclusive: cmp.op == valcmp.OpLte, IsSet: true}
			bs.isExact = false
			if canSubsume {
				bs.upperParamConjIdx = cmp.conjIdx
				bs.requiredParts[cmp.conjIdx] = 1
			}
		}
	}
}

func tightenStaticBound(
	bs *colBoundState,
	isLower bool,
	val record.Value,
	incl bool,
	conjIdx int,
	recordSubsumed bool,
) bool {
	ep := &bs.upper
	if isLower {
		ep = &bs.lower
	}
	if !ep.IsSet || ep.Expr != nil {
		*ep = BoundEndpoint{Value: val, Inclusive: incl, IsSet: true}
		if isLower {
			bs.lowerParamConjIdx = -1
		} else {
			bs.upperParamConjIdx = -1
		}
		bs.isExact = false
		if recordSubsumed && conjIdx >= 0 {
			bs.subsumedConjs = append(bs.subsumedConjs, conjIdx)
		}
		return true
	}
	c, err := valcmp.CompareOrder(val, ep.Value, valcmp.OrderOptions{})
	if err != nil {
		return false
	}
	if recordSubsumed && conjIdx >= 0 {
		bs.subsumedConjs = append(bs.subsumedConjs, conjIdx)
	}
	tighter := (isLower && c > 0) || (!isLower && c < 0) || (c == 0 && !incl && ep.Inclusive)
	if tighter {
		*ep = BoundEndpoint{Value: val, Inclusive: incl, IsSet: true}
		bs.isExact = false
	}
	return true
}

func (bs *colBoundState) resolvedSubsumedConjs() []int {
	var out []int
	for _, ci := range bs.subsumedConjs {
		req := bs.requiredParts[ci]
		if req > 0 && bs.appliedParts[ci] < req {
			continue
		}
		out = append(out, ci)
	}
	if bs.lower.IsSet && bs.lower.Expr != nil && bs.lowerParamConjIdx >= 0 &&
		bs.upper.IsSet && bs.upper.Expr != nil && bs.upperParamConjIdx == bs.lowerParamConjIdx {
		if !slices.Contains(out, bs.lowerParamConjIdx) {
			out = append(out, bs.lowerParamConjIdx)
		}
		return out
	}
	if bs.lower.IsSet && bs.lower.Expr != nil && bs.lowerParamConjIdx >= 0 &&
		bs.requiredParts[bs.lowerParamConjIdx] == 1 && !slices.Contains(out, bs.lowerParamConjIdx) {
		out = append(out, bs.lowerParamConjIdx)
	}
	if bs.upper.IsSet && bs.upper.Expr != nil && bs.upperParamConjIdx >= 0 &&
		bs.requiredParts[bs.upperParamConjIdx] == 1 && !slices.Contains(out, bs.upperParamConjIdx) {
		out = append(out, bs.upperParamConjIdx)
	}
	return out
}

func checkStaticBoundConsistency(bs *colBoundState) {
	if !bs.lower.IsSet || !bs.upper.IsSet || bs.lower.Expr != nil || bs.upper.Expr != nil {
		bs.isExact = false
		return
	}
	c, err := valcmp.CompareOrder(bs.lower.Value, bs.upper.Value, valcmp.OrderOptions{})
	if err != nil {
		return
	}
	if c > 0 || (c == 0 && (!bs.lower.Inclusive || !bs.upper.Inclusive)) {
		bs.empty = true
		return
	}
	if c == 0 && bs.lower.Inclusive && bs.upper.Inclusive {
		bs.isExact = true
	}
}

func (bs *colBoundState) toColumnRange() ColumnRange {
	return ColumnRange{
		ColumnName: bs.colName,
		ColumnIdx:  bs.colIdx,
		Type:       bs.recType,
		Lower:      bs.lower,
		Upper:      bs.upper,
		IsExact:    bs.isExact,
	}
}
