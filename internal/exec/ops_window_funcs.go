package exec

import (
	"cmp"
	"fmt"
	"math"
	"time"

	"ghala.dev/internal/eval"
	"ghala.dev/internal/prql/ir"
	"ghala.dev/internal/record"
	"ghala.dev/internal/valcmp"
)

func (o *windowOp) preparePartition(partIdx int) error {
	o.releasePerPartState()
	o.curPartIdx = partIdx
	o.curRank = 1
	o.curDenseRank = 1
	p := &o.parts[partIdx]

	// Classify NULL and NaN regions for FrameRange.
	if o.tmpl.frame != nil && o.tmpl.frame.Kind == ir.FrameRange && len(o.tmpl.orderKeys) > 0 {
		rows := p.rows
		nonNullEnd := len(rows)
		for nonNullEnd > 0 {
			r := rows[nonNullEnd-1]
			if !o.orderKeyVecs[r.batchIdx][0].IsNull(int(r.rowIdx)) {
				break
			}
			nonNullEnd--
		}
		o.nonNullEnd = nonNullEnd
		if o.tmpl.orderKeys[0].desc {
			fs := 0
			for fs < nonNullEnd {
				v := o.orderKeyVecs[rows[fs].batchIdx][0].GetValue(int(rows[fs].rowIdx))
				if v.Type() != record.TypeFloat || !math.IsNaN(v.Float64()) {
					break
				}
				fs++
			}
			o.finiteStart = fs
			o.finiteEnd = nonNullEnd
		} else {
			fe := nonNullEnd
			for fe > 0 {
				v := o.orderKeyVecs[rows[fe-1].batchIdx][0].GetValue(int(rows[fe-1].rowIdx))
				if v.Type() != record.TypeFloat || !math.IsNaN(v.Float64()) {
					break
				}
				fe--
			}
			o.finiteStart = 0
			o.finiteEnd = fe
		}
	}

	// Unframed broadcast: precompute each aggregate call + first/last once per partition.
	if o.tmpl.frame == nil {
		o.partBroadcast = make([]record.Value, len(o.tmpl.calls))
		for ci, call := range o.tmpl.calls {
			switch call.kind {
			case winFirst:
				if len(p.rows) == 0 {
					o.partBroadcast[ci] = record.NullValue()
				} else {
					r0 := p.rows[0]
					o.partBroadcast[ci] = o.callArgVecs[r0.batchIdx][ci].GetValue(int(r0.rowIdx)).Clone()
				}
			case winLast:
				if len(p.rows) == 0 {
					o.partBroadcast[ci] = record.NullValue()
				} else {
					rN := p.rows[len(p.rows)-1]
					o.partBroadcast[ci] = o.callArgVecs[rN.batchIdx][ci].GetValue(int(rN.rowIdx)).Clone()
				}
			case winAgg:
				spec := &o.tmpl.aggSpecs[call.aggIdx]
				var st aggState
				for _, r := range p.rows {
					if spec.kind == aggCountAll {
						st.count++
						continue
					}
					av := o.callArgVecs[r.batchIdx][ci]
					if av.IsNull(int(r.rowIdx)) {
						continue
					}
					alloc, err := st.addNonNull(spec, av.GetValue(int(r.rowIdx)), o.mem)
					o.stats.AllocBytes += alloc
					if err != nil {
						st.release(o.mem)
						return err
					}
				}
				val, err := st.finalize(spec)
				st.release(o.mem)
				if err != nil {
					return err
				}
				o.partBroadcast[ci] = val
				if o.mem != nil {
					if b := valueHeapBytes(val); b > 0 {
						if rerr := o.mem.Reserve(b); rerr != nil {
							return rerr
						}
						o.broadcastReserved += b
						o.stats.AllocBytes += b
					}
				}
			}
		}
		o.partAggDone = true
		return nil
	}

	// Expanding FrameRows (Start == nil && *End == 0): incremental O(N) accumulator.
	if o.tmpl.frame.Kind == ir.FrameRows && o.tmpl.frame.Start == nil &&
		o.tmpl.frame.End != nil && *o.tmpl.frame.End == 0 {
		o.runningAggs = make([]aggState, len(o.tmpl.calls))
		o.runningUpTo = -1
	}
	// Expanding FrameRange (Start == nil && *End == 0): incremental O(N) accumulator by peer group.
	if o.tmpl.frame.Kind == ir.FrameRange && o.tmpl.frame.Start == nil &&
		o.tmpl.frame.End != nil && *o.tmpl.frame.End == 0 {
		o.runningAggs = make([]aggState, len(o.tmpl.calls))
		o.runningUpTo = -1
	}
	return nil
}

func (o *windowOp) peerRange(p *winPartition, r int) (lo, hi int, err error) {
	if len(o.tmpl.orderKeys) == 0 {
		return 0, len(p.rows) - 1, nil
	}
	lo = r
	for lo > 0 {
		c, err := o.compareOrderRows(p.rows[lo-1], p.rows[r])
		if err != nil {
			return 0, 0, err
		}
		if c != 0 {
			break
		}
		lo--
	}
	hi = r
	for hi+1 < len(p.rows) {
		c, err := o.compareOrderRows(p.rows[hi+1], p.rows[r])
		if err != nil {
			return 0, 0, err
		}
		if c != 0 {
			break
		}
		hi++
	}
	return lo, hi, nil
}

func clampRowOffset(cur, partLen int, offset float64) int {
	if offset <= -float64(partLen+1) {
		return -1
	}
	if offset >= float64(partLen+1) {
		return partLen
	}
	return cur + int(offset)
}

func (o *windowOp) frameRangeBounds(p *winPartition, r int) (lo, hi int, empty bool, err error) {
	partLen := len(p.rows)
	f := o.tmpl.frame
	if f == nil {
		return 0, partLen - 1, partLen == 0, nil
	}
	if f.Kind == ir.FrameRows {
		lo = 0
		if f.Start != nil {
			lo = clampRowOffset(r, partLen, *f.Start)
		}
		hi = partLen - 1
		if f.End != nil {
			hi = clampRowOffset(r, partLen, *f.End)
		}
		if lo > hi || hi < 0 || lo >= partLen {
			return 0, -1, true, nil
		}
		return max(lo, 0), min(hi, partLen-1), false, nil
	}

	// FrameRange:
	if f.Start == nil && f.End == nil {
		return 0, partLen - 1, partLen == 0, nil
	}
	if (f.Start == nil || *f.Start == 0) && (f.End == nil || *f.End == 0) {
		pLo, pHi, err := o.peerRange(p, r)
		if err != nil {
			return 0, 0, false, err
		}
		lo = 0
		if f.Start != nil {
			lo = pLo
		}
		hi = partLen - 1
		if f.End != nil {
			hi = pHi
		}
		return lo, hi, lo > hi, nil
	}

	// Non-zero numeric offset on 1 order key.
	if f.Start != nil && f.End != nil && *f.Start > *f.End {
		return 0, -1, true, nil
	}

	row := p.rows[r]
	cur := o.orderKeyVecs[row.batchIdx][0].GetValue(int(row.rowIdx))
	if cur.IsNull() {
		lo = o.nonNullEnd
		if f.Start == nil {
			lo = 0
		}
		hi = partLen - 1
		return lo, hi, lo > hi, nil
	}
	if cur.Type() == record.TypeFloat && math.IsNaN(cur.Float64()) {
		var nanLo, nanHi int
		if o.tmpl.orderKeys[0].desc {
			nanLo, nanHi = 0, o.finiteStart-1
		} else {
			nanLo, nanHi = o.finiteEnd, o.nonNullEnd-1
		}
		lo = nanLo
		if f.Start == nil {
			lo = 0
		}
		hi = nanHi
		if f.End == nil {
			hi = partLen - 1
		}
		return lo, hi, lo > hi, nil
	}

	desc := o.tmpl.orderKeys[0].desc
	enumID := o.tmpl.orderKeys[0].enumID

	if f.Start == nil {
		lo = 0
	} else if *f.Start == 0 {
		pLo, _, err := o.peerRange(p, r)
		if err != nil {
			return 0, 0, false, err
		}
		lo = pLo
	} else {
		bound, dir, err := rangeOffsetTarget(cur, *f.Start, desc)
		if err != nil {
			return 0, 0, false, err
		}
		switch dir {
		case -1: // bound is below all values (in sort direction: before finiteStart)
			lo = o.finiteStart
		case 1: // bound is above all values (after finiteEnd)
			lo = o.finiteEnd
		default:
			lo, err = searchRangeLower(p.rows, o.orderKeyVecs, o.finiteStart, o.finiteEnd, bound, desc, enumID)
			if err != nil {
				return 0, 0, false, err
			}
		}
	}

	if f.End == nil {
		hi = partLen - 1
	} else if *f.End == 0 {
		_, pHi, err := o.peerRange(p, r)
		if err != nil {
			return 0, 0, false, err
		}
		hi = pHi
	} else {
		bound, dir, err := rangeOffsetTarget(cur, *f.End, desc)
		if err != nil {
			return 0, 0, false, err
		}
		switch dir {
		case -1:
			hi = o.finiteStart - 1
		case 1:
			hi = o.finiteEnd - 1
		default:
			hi, err = searchRangeUpper(p.rows, o.orderKeyVecs, o.finiteStart, o.finiteEnd, bound, desc, enumID)
			if err != nil {
				return 0, 0, false, err
			}
		}
	}

	if lo > hi {
		return 0, -1, true, nil
	}
	return lo, hi, false, nil
}

// rangeOffsetTarget computes cur + offset (or cur - offset when desc), returning
// dir=-1 if the target falls strictly before all finite sorted values, dir=+1 if
// strictly after, or dir=0 with the concrete bound value.
func rangeOffsetTarget(cur record.Value, offset float64, desc bool) (record.Value, int, error) {
	if desc {
		offset = -offset
	}
	dirForInf := func(sign int) int {
		if desc {
			return -sign
		}
		return sign
	}

	switch cur.Type() {
	case record.TypeInt:
		ci := cur.Int64()
		if offset == math.Trunc(offset) && offset >= -0x1p63 && offset < 0x1p63 {
			oi := int64(offset)
			if oi > 0 && ci > math.MaxInt64-oi {
				return record.Value{}, dirForInf(1), nil
			}
			if oi < 0 && ci < math.MinInt64-oi {
				return record.Value{}, dirForInf(-1), nil
			}
			return record.IntValue(ci + oi), 0, nil
		}
		return record.FloatValue(float64(ci) + offset), 0, nil
	case record.TypeFloat:
		return record.FloatValue(cur.Float64() + offset), 0, nil
	case record.TypeDate:
		target := float64(cur.DateDays()) + offset
		if target < math.MinInt32 {
			return record.Value{}, dirForInf(-1), nil
		}
		if target > math.MaxInt32 {
			return record.Value{}, dirForInf(1), nil
		}
		return record.FloatValue(target), 0, nil
	case record.TypeTime:
		target := float64(cur.TimeNanos()) + offset*float64(time.Second)
		return record.FloatValue(target), 0, nil
	case record.TypeTimestamp:
		sec, nsec := cur.Timestamp()
		totalNanos := offset * float64(time.Second)
		secDelta := math.Trunc(totalNanos / float64(time.Second))
		nsecDelta := totalNanos - secDelta*float64(time.Second)
		newSecF := float64(sec) + secDelta
		newNsec := int64(nsec) + int64(math.Round(nsecDelta))
		if newNsec >= int64(time.Second) {
			newNsec -= int64(time.Second)
			newSecF++
		} else if newNsec < 0 {
			newNsec += int64(time.Second)
			newSecF--
		}
		if newSecF < -0x1p63 {
			return record.Value{}, dirForInf(-1), nil
		}
		if newSecF >= 0x1p63 {
			return record.Value{}, dirForInf(1), nil
		}
		v, err := record.TimestampValue(int64(newSecF), uint32(newNsec))
		if err != nil {
			return record.Value{}, 0, err
		}
		return v, 0, nil
	default:
		return record.Value{}, 0, fmt.Errorf("%w: range frame offset unsupported for type %s",
			record.ErrTypeMismatch, cur.Type())
	}
}

func compareOrderWithTarget(val, target record.Value, desc bool, enumID int) (int, error) {
	if val.Type() == record.TypeDate && target.Type() == record.TypeFloat {
		c := cmp.Compare(float64(val.DateDays()), target.Float64())
		if desc {
			c = -c
		}
		return c, nil
	}
	if val.Type() == record.TypeTime && target.Type() == record.TypeFloat {
		c := cmp.Compare(float64(val.TimeNanos()), target.Float64())
		if desc {
			c = -c
		}
		return c, nil
	}
	return valcmp.CompareOrder(val, target, valcmp.OrderOptions{
		Desc:        desc,
		NullsFirst:  false,
		LeftEnumID:  enumID,
		RightEnumID: enumID,
	})
}

func searchRangeLower(
	rows []winRowRef,
	orderVecs [][]*eval.Vector,
	lo, hi int,
	target record.Value,
	desc bool,
	enumID int,
) (int, error) {
	l, r := lo, hi
	for l < r {
		m := l + (r-l)/2
		ref := rows[m]
		v := orderVecs[ref.batchIdx][0].GetValue(int(ref.rowIdx))
		c, err := compareOrderWithTarget(v, target, desc, enumID)
		if err != nil {
			return 0, err
		}
		if c < 0 {
			l = m + 1
		} else {
			r = m
		}
	}
	return l, nil
}

func searchRangeUpper(
	rows []winRowRef,
	orderVecs [][]*eval.Vector,
	lo, hi int,
	target record.Value,
	desc bool,
	enumID int,
) (int, error) {
	l, r := lo, hi
	for l < r {
		m := l + (r-l)/2
		ref := rows[m]
		v := orderVecs[ref.batchIdx][0].GetValue(int(ref.rowIdx))
		c, err := compareOrderWithTarget(v, target, desc, enumID)
		if err != nil {
			return 0, err
		}
		if c <= 0 {
			l = m + 1
		} else {
			r = m
		}
	}
	return l - 1, nil
}

func (o *windowOp) evalWinCallAtRow(p *winPartition, r, ci int) (record.Value, error) {
	call := &o.tmpl.calls[ci]
	row := p.rows[r]

	switch call.kind {
	case winRowNumber:
		return record.IntValue(int64(r + 1)), nil
	case winRank:
		return record.IntValue(o.curRank), nil
	case winRankDense:
		return record.IntValue(o.curDenseRank), nil
	case winLag, winLead:
		offset := call.constOffset
		if !call.hasConstOffset {
			ov := o.callOffsetVecs[row.batchIdx][ci]
			if ov.IsNull(int(row.rowIdx)) {
				return record.NullValue(), nil
			}
			val := ov.GetValue(int(row.rowIdx))
			if val.Type() != record.TypeInt || val.Int64() < 0 {
				return record.Value{}, fmt.Errorf(
					"%w: lag/lead offset must be a non-negative integer",
					ErrInvalidArgument,
				)
			}
			offset = val.Int64()
		}
		var target int64
		if call.kind == winLag {
			target = int64(r) - offset
		} else {
			target = int64(r) + offset
		}
		if target < 0 || target >= int64(len(p.rows)) {
			if call.defEval != nil {
				return o.callDefVecs[row.batchIdx][ci].GetValue(int(row.rowIdx)).Clone(), nil
			}
			return record.NullValue(), nil
		}
		tr := p.rows[target]
		return o.callArgVecs[tr.batchIdx][ci].GetValue(int(tr.rowIdx)).Clone(), nil
	}

	if o.partAggDone {
		return o.partBroadcast[ci].Clone(), nil
	}

	// Incremental expanding frame optimization.
	if o.runningAggs != nil && call.kind == winAgg {
		spec := &o.tmpl.aggSpecs[call.aggIdx]
		targetUpTo := r
		if o.tmpl.frame.Kind == ir.FrameRange {
			if o.runningUpTo < r {
				if len(o.tmpl.orderKeys) == 0 {
					targetUpTo = len(p.rows) - 1
				} else {
					hi := r
					for hi+1 < len(p.rows) {
						c, err := o.compareOrderRows(p.rows[hi+1], p.rows[r])
						if err != nil {
							return record.Value{}, err
						}
						if c != 0 {
							break
						}
						hi++
					}
					targetUpTo = hi
				}
			} else {
				targetUpTo = o.runningUpTo
			}
		}
		for o.runningUpTo < targetUpTo {
			o.runningUpTo++
			addRow := p.rows[o.runningUpTo]
			for cIdx := range o.tmpl.calls {
				if o.tmpl.calls[cIdx].kind != winAgg {
					continue
				}
				cSpec := &o.tmpl.aggSpecs[o.tmpl.calls[cIdx].aggIdx]
				if cSpec.kind == aggCountAll {
					o.runningAggs[cIdx].count++
					continue
				}
				av := o.callArgVecs[addRow.batchIdx][cIdx]
				if av.IsNull(int(addRow.rowIdx)) {
					continue
				}
				alloc, err := o.runningAggs[cIdx].addNonNull(cSpec, av.GetValue(int(addRow.rowIdx)), o.mem)
				o.stats.AllocBytes += alloc
				if err != nil {
					return record.Value{}, err
				}
			}
		}
		return o.runningAggs[ci].finalize(spec)
	}

	lo, hi, empty, err := o.frameRangeBounds(p, r)
	if err != nil {
		return record.Value{}, err
	}

	switch call.kind {
	case winFirst:
		if empty {
			return record.NullValue(), nil
		}
		tr := p.rows[lo]
		return o.callArgVecs[tr.batchIdx][ci].GetValue(int(tr.rowIdx)).Clone(), nil
	case winLast:
		if empty {
			return record.NullValue(), nil
		}
		tr := p.rows[hi]
		return o.callArgVecs[tr.batchIdx][ci].GetValue(int(tr.rowIdx)).Clone(), nil
	case winAgg:
		spec := &o.tmpl.aggSpecs[call.aggIdx]
		var st aggState
		if !empty {
			if spec.kind == aggCountAll {
				st.count = int64(hi - lo + 1)
			} else {
				for k := lo; k <= hi; k++ {
					kr := p.rows[k]
					av := o.callArgVecs[kr.batchIdx][ci]
					if av.IsNull(int(kr.rowIdx)) {
						continue
					}
					alloc, err := st.addNonNull(spec, av.GetValue(int(kr.rowIdx)), o.mem)
					o.stats.AllocBytes += alloc
					if err != nil {
						st.release(o.mem)
						return record.Value{}, err
					}
				}
			}
		}
		val, err := st.finalize(spec)
		st.release(o.mem)
		return val, err
	default:
		return record.Value{}, fmt.Errorf("%w: unsupported window call kind %d", ErrUnimplemented, call.kind)
	}
}
