package ghala

import (
	"container/list"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"ghala.dev/internal/exec"
	"ghala.dev/internal/prql"
	"ghala.dev/internal/record"
)

// ScanStruct scans the current row of rows into the struct pointed to by dst.
func ScanStruct(rows *Rows, dst any) error {
	if rows == nil {
		return fmt.Errorf("%w: nil Rows", ErrInvalidArgument)
	}
	return rows.ScanStruct(dst)
}

type colMeta struct {
	name     string
	segments []string
	fields   []colMeta
}

type structCacheKey struct {
	typ       reflect.Type
	schemaKey string
}

const maxStructPlanCacheEntries = 1024

type structPlanCacheEntry struct {
	key  structCacheKey
	plan *structPlan
}

type structPlanLRU struct {
	mu      sync.Mutex
	entries map[structCacheKey]*list.Element
	order   *list.List
	maxSize int
}

var structPlanCache = &structPlanLRU{
	entries: make(map[structCacheKey]*list.Element, 64),
	order:   list.New(),
	maxSize: maxStructPlanCacheEntries,
}

func (c *structPlanLRU) get(key structCacheKey) (*structPlan, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(elem)
	return elem.Value.(*structPlanCacheEntry).plan, true
}

func (c *structPlanLRU) put(key structCacheKey, plan *structPlan) *structPlan {
	c.mu.Lock()
	defer c.mu.Unlock()
	if elem, ok := c.entries[key]; ok {
		c.order.MoveToFront(elem)
		return elem.Value.(*structPlanCacheEntry).plan
	}
	if len(c.entries) >= c.maxSize && c.order.Len() > 0 {
		back := c.order.Back()
		c.order.Remove(back)
		delete(c.entries, back.Value.(*structPlanCacheEntry).key)
	}
	elem := c.order.PushFront(&structPlanCacheEntry{key: key, plan: plan})
	c.entries[key] = elem
	return plan
}

func structPlanCacheLen() int {
	structPlanCache.mu.Lock()
	defer structPlanCache.mu.Unlock()
	return len(structPlanCache.entries)
}

type setterKind uint8

const (
	setterUnsupported setterKind = iota
	setterBool
	setterInt
	setterUint
	setterFloat
	setterString
	setterBytes
	setterTime
	setterDuration
	setterUUID
	setterAny
	setterScanner
	setterPtr
	setterStruct
)

type fieldSpec struct {
	kind       setterKind
	elem       *fieldSpec          // for setterPtr
	elemType   reflect.Type        // for setterPtr / setterStruct
	structCols []structFieldTarget // for setterStruct (ordered by struct field index)
}

type structFieldTarget struct {
	fieldIdx int
	path     []int
	spec     fieldSpec
}

type ptrPrefixSpec struct {
	path     []int
	elemType reflect.Type
}

type ptrGroup struct {
	prefixPath []int
	elemType   reflect.Type
	colIndices []int
}

type colBinding struct {
	colIdx    int
	path      []int
	hasPtrSeg bool
	spec      fieldSpec
}

type structPlan struct {
	cols      []colBinding
	ptrGroups []ptrGroup
}

func (r *Rows) initSchemaMeta() {
	if r.schemaInit {
		return
	}
	r.schemaInit = true
	r.cols = r.rows.ColumnNamesRef()
	pcols := r.rows.PRQLColumnsRef()
	var b strings.Builder
	if len(pcols) > 0 {
		writePRQLSchemaKey(&b, pcols)
	} else {
		writeNameSchemaKey(&b, r.cols)
	}
	r.schemaKey = b.String()
}

func (r *Rows) ensureColMeta() []colMeta {
	if r.colMeta != nil {
		return r.colMeta
	}
	pcols := r.rows.PRQLColumnsRef()
	if len(pcols) > 0 {
		r.colMeta = colMetaFromPRQL(pcols)
		return r.colMeta
	}
	r.colMeta = make([]colMeta, len(r.cols))
	for i, name := range r.cols {
		r.colMeta[i] = colMeta{name: name}
	}
	return r.colMeta
}

func colMetaFromPRQL(pcols []prql.Column) []colMeta {
	if len(pcols) == 0 {
		return nil
	}
	out := make([]colMeta, len(pcols))
	for i, c := range pcols {
		var segs []string
		if len(c.Segments) > 0 {
			segs = slices.Clone(c.Segments)
		}
		out[i] = colMeta{
			name:     c.Name,
			segments: segs,
			fields:   colMetaFromPRQL(c.Fields),
		}
	}
	return out
}

func writePRQLSchemaKey(b *strings.Builder, cols []prql.Column) {
	b.WriteByte('[')
	for i, c := range cols {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(len(c.Name)))
		b.WriteByte(':')
		b.WriteString(c.Name)
		if len(c.Segments) > 0 {
			b.WriteByte('(')
			for j, s := range c.Segments {
				if j > 0 {
					b.WriteByte('.')
				}
				b.WriteString(s)
			}
			b.WriteByte(')')
		}
		if len(c.Fields) > 0 {
			writePRQLSchemaKey(b, c.Fields)
		}
	}
	b.WriteByte(']')
}

func writeNameSchemaKey(b *strings.Builder, cols []string) {
	b.WriteByte('[')
	for i, name := range cols {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Itoa(len(name)))
		b.WriteByte(':')
		b.WriteString(name)
	}
	b.WriteByte(']')
}

func (r *Rows) scanStruct(dst any) error {
	if dst == nil {
		return fmt.Errorf("%w: ScanStruct destination must be a non-nil pointer to struct", ErrInvalidArgument)
	}
	rv := reflect.ValueOf(dst)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return fmt.Errorf("%w: ScanStruct destination %T must be a non-nil pointer to struct", ErrInvalidArgument, dst)
	}
	elem := rv.Elem()
	if elem.Kind() != reflect.Struct {
		return fmt.Errorf("%w: ScanStruct destination %T must point to a struct", ErrInvalidArgument, dst)
	}

	ch, phys, direct := r.rows.CurrentChunkRow()
	var raw []record.Value
	if !direct {
		var err error
		raw, err = r.rows.RawRow()
		if err != nil {
			return err
		}
	}

	r.initSchemaMeta()

	dstType := elem.Type()
	var plan *structPlan
	if r.lastType == dstType && r.lastPlan != nil {
		plan = r.lastPlan
	} else {
		key := structCacheKey{typ: dstType, schemaKey: r.schemaKey}
		if cached, ok := structPlanCache.get(key); ok {
			plan = cached
		} else {
			built, berr := buildStructPlan(dstType, r.ensureColMeta())
			if berr != nil {
				return berr
			}
			plan = structPlanCache.put(key, built)
		}
		r.lastType = dstType
		r.lastPlan = plan
	}

	if direct {
		return plan.applyChunk(elem, ch, phys)
	}
	return plan.apply(elem, raw)
}

type structNode struct {
	fieldsByExact map[string]structEntry
	fieldsByFold  map[string]structEntry
}

type structEntry struct {
	path        []int
	ptrPrefixes []ptrPrefixSpec
	typ         reflect.Type
	tagged      bool
	depth       int
	nested      *structNode
	isPtrStruct bool
}

var (
	timeType     = reflect.TypeFor[time.Time]()
	durationType = reflect.TypeFor[time.Duration]()
	uuidType     = reflect.TypeFor[[16]byte]()
	bytesType    = reflect.TypeFor[[]byte]()
	scannerType  = reflect.TypeFor[sql.Scanner]()
)

func indexStructType(t reflect.Type) *structNode {
	node := &structNode{
		fieldsByExact: make(map[string]structEntry),
		fieldsByFold:  make(map[string]structEntry),
	}
	collectStructEntries(t, nil, nil, 0, node)
	return node
}

func collectStructEntries(
	t reflect.Type,
	prefix []int,
	ptrPrefixes []ptrPrefixSpec,
	depth int,
	node *structNode,
) {
	for i := range t.NumField() {
		f := t.Field(i)
		tagName, tagged, skip := parseGhalaTag(f.Tag.Get("ghala"))
		if skip {
			continue
		}

		ft := f.Type
		elemType := ft
		isPtr := false
		if elemType.Kind() == reflect.Pointer {
			elemType = elemType.Elem()
			isPtr = true
		}
		isCompositeStruct := elemType.Kind() == reflect.Struct && elemType != timeType && !isScannerType(ft)

		if !f.IsExported() {
			// Only untagged non-pointer embedded structs may expose exported promoted fields.
			if !f.Anonymous || tagged || isPtr || !isCompositeStruct {
				continue
			}
		}

		path := make([]int, len(prefix)+1)
		copy(path, prefix)
		path[len(prefix)] = i

		if f.Anonymous && !tagged && isCompositeStruct {
			nextPtrs := ptrPrefixes
			if isPtr {
				nextPtrs = make([]ptrPrefixSpec, len(ptrPrefixes)+1)
				copy(nextPtrs, ptrPrefixes)
				nextPtrs[len(ptrPrefixes)] = ptrPrefixSpec{path: path, elemType: elemType}
			}
			collectStructEntries(elemType, path, nextPtrs, depth+1, node)
			continue
		}

		name := f.Name
		if tagged && tagName != "" {
			name = tagName
		}

		var nested *structNode
		if isCompositeStruct {
			nested = indexStructType(elemType)
		}

		entry := structEntry{
			path:        path,
			ptrPrefixes: ptrPrefixes,
			typ:         ft,
			tagged:      tagged && tagName != "",
			depth:       depth,
			nested:      nested,
			isPtrStruct: isPtr && isCompositeStruct,
		}
		putStructEntry(node, name, entry)
	}
}

func putStructEntry(node *structNode, name string, entry structEntry) {
	if existing, ok := node.fieldsByExact[name]; !ok || entryWins(entry, existing) {
		node.fieldsByExact[name] = entry
	}
	fold := strings.ToLower(name)
	if existing, ok := node.fieldsByFold[fold]; !ok || entryWins(entry, existing) {
		node.fieldsByFold[fold] = entry
	}
}

func entryWins(candidate, existing structEntry) bool {
	if candidate.depth != existing.depth {
		return candidate.depth < existing.depth
	}
	return candidate.tagged && !existing.tagged
}

func (n *structNode) lookup(name string) (structEntry, bool) {
	if n == nil {
		return structEntry{}, false
	}
	if e, ok := n.fieldsByExact[name]; ok {
		return e, true
	}
	if e, ok := n.fieldsByFold[strings.ToLower(name)]; ok {
		return e, true
	}
	return structEntry{}, false
}

func parseGhalaTag(tag string) (name string, tagged, skip bool) {
	if tag == "" {
		return "", false, false
	}
	if tag == "-" {
		return "", true, true
	}
	if head, _, ok := strings.Cut(tag, ","); ok {
		if head == "-" {
			return "", true, true
		}
		return head, head != "", false
	}
	return tag, true, false
}

func isScannerType(t reflect.Type) bool {
	if t.Implements(scannerType) {
		return true
	}
	if t.Kind() != reflect.Pointer {
		return reflect.PointerTo(t).Implements(scannerType)
	}
	return false
}

func buildStructPlan(t reflect.Type, cols []colMeta) (*structPlan, error) {
	root := indexStructType(t)
	plan := &structPlan{}
	ptrGroupByKey := make(map[string]int)

	for colIdx, cm := range cols {
		entry, ptrPrefixes, ok := resolveColumnEntry(root, cm)
		if !ok {
			continue
		}
		spec, err := buildFieldSpec(entry.typ, cm.fields, entry.nested)
		if err != nil {
			return nil, fmt.Errorf("%w: column %q: %w", ErrInvalidArgument, cm.name, err)
		}

		for _, pfx := range ptrPrefixes {
			pk := pathKey(pfx.path)
			gid, exists := ptrGroupByKey[pk]
			if !exists {
				gid = len(plan.ptrGroups)
				ptrGroupByKey[pk] = gid
				plan.ptrGroups = append(plan.ptrGroups, ptrGroup{
					prefixPath: pfx.path,
					elemType:   pfx.elemType,
				})
			}
			plan.ptrGroups[gid].colIndices = append(plan.ptrGroups[gid].colIndices, colIdx)
		}

		plan.cols = append(plan.cols, colBinding{
			colIdx:    colIdx,
			path:      entry.path,
			hasPtrSeg: len(ptrPrefixes) > 0,
			spec:      spec,
		})
	}

	sort.Slice(plan.ptrGroups, func(i, j int) bool {
		return len(plan.ptrGroups[i].prefixPath) < len(plan.ptrGroups[j].prefixPath)
	})
	return plan, nil
}

func pathKey(path []int) string {
	var b strings.Builder
	for i, idx := range path {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(strconv.Itoa(idx))
	}
	return b.String()
}

func shiftPtrPrefixes(base []int, pfxs []ptrPrefixSpec) []ptrPrefixSpec {
	if len(pfxs) == 0 {
		return nil
	}
	out := make([]ptrPrefixSpec, len(pfxs))
	for i, p := range pfxs {
		joined := make([]int, len(base)+len(p.path))
		copy(joined, base)
		copy(joined[len(base):], p.path)
		out[i] = ptrPrefixSpec{path: joined, elemType: p.elemType}
	}
	return out
}

func resolveColumnEntry(root *structNode, cm colMeta) (structEntry, []ptrPrefixSpec, bool) {
	// Direct exact or folded match (supports flat `ghala:"location.zip"` tags too).
	if e, ok := root.lookup(cm.name); ok {
		return e, e.ptrPrefixes, true
	}

	segs := cm.segments
	if len(segs) == 0 && strings.Contains(cm.name, ".") {
		segs = strings.Split(cm.name, ".")
	}
	if len(segs) <= 1 {
		return structEntry{}, nil, false
	}

	cur := root
	var fullPath []int
	var allPtrPrefixes []ptrPrefixSpec

	for i, seg := range segs {
		e, ok := cur.lookup(seg)
		if !ok {
			return structEntry{}, nil, false
		}
		allPtrPrefixes = append(allPtrPrefixes, shiftPtrPrefixes(fullPath, e.ptrPrefixes)...)

		joined := make([]int, len(fullPath)+len(e.path))
		copy(joined, fullPath)
		copy(joined[len(fullPath):], e.path)
		fullPath = joined

		if i < len(segs)-1 {
			if e.isPtrStruct {
				allPtrPrefixes = append(allPtrPrefixes, ptrPrefixSpec{
					path:     slices.Clone(fullPath),
					elemType: e.typ.Elem(),
				})
			}
			if e.nested == nil {
				return structEntry{}, nil, false
			}
			cur = e.nested
		} else {
			e.path = fullPath
			return e, allPtrPrefixes, true
		}
	}
	return structEntry{}, nil, false
}

func buildFieldSpec(t reflect.Type, subCols []colMeta, nested *structNode) (fieldSpec, error) {
	if t.Kind() == reflect.Pointer {
		elemSpec, err := buildFieldSpec(t.Elem(), subCols, nested)
		if err != nil {
			return fieldSpec{}, err
		}
		return fieldSpec{
			kind:     setterPtr,
			elem:     &elemSpec,
			elemType: t.Elem(),
		}, nil
	}
	if isScannerType(t) {
		return fieldSpec{kind: setterScanner}, nil
	}
	if t == timeType {
		return fieldSpec{kind: setterTime}, nil
	}
	if t == durationType {
		return fieldSpec{kind: setterDuration}, nil
	}
	if t == uuidType {
		return fieldSpec{kind: setterUUID}, nil
	}
	if t == bytesType {
		return fieldSpec{kind: setterBytes}, nil
	}

	switch t.Kind() {
	case reflect.Bool:
		return fieldSpec{kind: setterBool}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return fieldSpec{kind: setterInt}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return fieldSpec{kind: setterUint}, nil
	case reflect.Float32, reflect.Float64:
		return fieldSpec{kind: setterFloat}, nil
	case reflect.String:
		return fieldSpec{kind: setterString}, nil
	case reflect.Interface:
		if t.NumMethod() == 0 {
			return fieldSpec{kind: setterAny}, nil
		}
		return fieldSpec{}, fmt.Errorf("unsupported interface field type %s", t)
	case reflect.Struct:
		if len(subCols) == 0 {
			return fieldSpec{}, fmt.Errorf("cannot scan scalar column into struct %s", t)
		}
		if nested == nil {
			nested = indexStructType(t)
		}
		var targets []structFieldTarget
		for idx, sub := range subCols {
			e, ok := nested.lookup(sub.name)
			if !ok {
				continue
			}
			subSpec, err := buildFieldSpec(e.typ, sub.fields, e.nested)
			if err != nil {
				return fieldSpec{}, err
			}
			targets = append(targets, structFieldTarget{
				fieldIdx: idx,
				path:     e.path,
				spec:     subSpec,
			})
		}
		return fieldSpec{
			kind:       setterStruct,
			elemType:   t,
			structCols: targets,
		}, nil
	default:
		return fieldSpec{}, fmt.Errorf("unsupported struct field type %s", t)
	}
}

func (p *structPlan) applyChunk(root reflect.Value, ch *exec.Chunk, physRow int) error {
	for i := range p.ptrGroups {
		pg := &p.ptrGroups[i]
		pv, ok := walkExistingField(root, pg.prefixPath)
		if !ok {
			continue
		}
		allNull := true
		for _, ci := range pg.colIndices {
			if ci < len(ch.Cols) && !ch.Cols[ci].IsNull(physRow) {
				allNull = false
				break
			}
		}
		if allNull {
			if !pv.IsNil() {
				pv.SetZero()
			}
		} else if pv.IsNil() {
			pv.Set(reflect.New(pg.elemType))
		}
	}

	for i := range p.cols {
		b := &p.cols[i]
		if b.colIdx >= len(ch.Cols) {
			continue
		}
		vec := ch.Cols[b.colIdx]
		var fv reflect.Value
		if b.hasPtrSeg {
			var ok bool
			fv, ok = walkExistingField(root, b.path)
			if !ok {
				continue
			}
		} else {
			fv = walkFieldPath(root, b.path)
		}
		if err := applyFieldSpecVec(fv, vec, physRow, &b.spec); err != nil {
			return fmt.Errorf("%w: column %d: %w", ErrInvalidArgument, b.colIdx, err)
		}
	}
	return nil
}

func (p *structPlan) apply(root reflect.Value, raw []record.Value) error {
	for i := range p.ptrGroups {
		pg := &p.ptrGroups[i]
		pv, ok := walkExistingField(root, pg.prefixPath)
		if !ok {
			continue
		}
		allNull := true
		for _, ci := range pg.colIndices {
			if ci < len(raw) && !raw[ci].IsNull() {
				allNull = false
				break
			}
		}
		if allNull {
			if !pv.IsNil() {
				pv.SetZero()
			}
		} else if pv.IsNil() {
			pv.Set(reflect.New(pg.elemType))
		}
	}

	for i := range p.cols {
		b := &p.cols[i]
		if b.colIdx >= len(raw) {
			continue
		}
		val := raw[b.colIdx]
		var fv reflect.Value
		if b.hasPtrSeg {
			var ok bool
			fv, ok = walkExistingField(root, b.path)
			if !ok {
				continue
			}
		} else {
			fv = walkFieldPath(root, b.path)
		}
		if err := applyFieldSpec(fv, val, &b.spec); err != nil {
			return fmt.Errorf("%w: column %d: %w", ErrInvalidArgument, b.colIdx, err)
		}
	}
	return nil
}

func walkFieldPath(v reflect.Value, path []int) reflect.Value {
	for _, idx := range path {
		if v.Kind() == reflect.Pointer {
			v = v.Elem()
		}
		v = v.Field(idx)
	}
	return v
}

func walkExistingField(v reflect.Value, path []int) (reflect.Value, bool) {
	for _, idx := range path {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}, false
			}
			v = v.Elem()
		}
		v = v.Field(idx)
	}
	return v, true
}

func walkAllocFieldPath(v reflect.Value, path []int) reflect.Value {
	for _, idx := range path {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(idx)
	}
	return v
}

func applyFieldSpecVec(fv reflect.Value, vec *exec.Vector, phys int, spec *fieldSpec) error {
	switch spec.kind {
	case setterPtr:
		if vec.IsNull(phys) {
			if !fv.IsNil() {
				fv.SetZero()
			}
			return nil
		}
		if fv.IsNil() {
			fv.Set(reflect.New(spec.elemType))
		}
		return applyFieldSpecVec(fv.Elem(), vec, phys, spec.elem)
	case setterBool:
		b, err := extractBoolVec(vec, phys)
		if err != nil {
			return err
		}
		fv.SetBool(b)
		return nil
	case setterInt:
		n, err := extractInt64Vec(vec, phys)
		if err != nil {
			return err
		}
		if fv.OverflowInt(n) {
			return fmt.Errorf("int64 %d overflows %s", n, fv.Type())
		}
		fv.SetInt(n)
		return nil
	case setterUint:
		n, err := extractInt64Vec(vec, phys)
		if err != nil {
			return err
		}
		if n < 0 || fv.OverflowUint(uint64(n)) {
			return fmt.Errorf("int64 %d overflows %s", n, fv.Type())
		}
		fv.SetUint(uint64(n))
		return nil
	case setterFloat:
		f, err := extractFloat64Vec(vec, phys)
		if err != nil {
			return err
		}
		if fv.OverflowFloat(f) {
			return fmt.Errorf("float64 %g overflows %s", f, fv.Type())
		}
		fv.SetFloat(f)
		return nil
	case setterString:
		s, err := extractStringVec(vec, phys)
		if err != nil {
			return err
		}
		fv.SetString(s)
		return nil
	case setterBytes:
		var buf []byte
		if err := scanBytesVecInto(vec, phys, &buf); err != nil {
			return err
		}
		fv.SetBytes(buf)
		return nil
	case setterDuration:
		d, err := extractDurationVec(vec, phys)
		if err != nil {
			return err
		}
		fv.SetInt(int64(d))
		return nil
	case setterUUID:
		u, err := extractUUIDVec(vec, phys)
		if err != nil {
			return err
		}
		if ptr, ok := reflect.TypeAssert[*[16]byte](fv.Addr()); ok {
			*ptr = u
			return nil
		}
		for i := range 16 {
			fv.Index(i).SetUint(uint64(u[i]))
		}
		return nil
	case setterTime:
		t, err := extractTimeVec(vec, phys)
		if err != nil {
			return err
		}
		if ptr, ok := reflect.TypeAssert[*time.Time](fv.Addr()); ok {
			*ptr = t
			return nil
		}
		fv.Set(reflect.ValueOf(t))
		return nil
	case setterAny:
		if vec.IsNull(phys) {
			fv.SetZero()
			return nil
		}
		v, err := vectorValueToAny(vec, phys)
		if err != nil {
			return err
		}
		fv.Set(reflect.ValueOf(v))
		return nil
	case setterScanner:
		v, err := vectorValueToAny(vec, phys)
		if err != nil {
			return err
		}
		if sc, ok := reflect.TypeAssert[sql.Scanner](fv.Addr()); ok {
			return sc.Scan(v)
		}
		return fmt.Errorf("%s does not implement sql.Scanner", fv.Type())
	case setterStruct:
		if vec.IsNull(phys) {
			return errors.New("cannot scan NULL into struct")
		}
		if vec.Type() != record.TypeStruct {
			return fmt.Errorf("cannot scan %s into struct %s", vec.Type(), fv.Type())
		}
		numFields := vec.NumChildren()
		for i := range spec.structCols {
			t := &spec.structCols[i]
			if t.fieldIdx >= numFields {
				continue
			}
			subVal := walkAllocFieldPath(fv, t.path)
			if err := applyFieldSpecVec(subVal, vec.Child(t.fieldIdx), phys, &t.spec); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported struct field type %s", fv.Type())
	}
}

func applyFieldSpec(fv reflect.Value, val record.Value, spec *fieldSpec) error {
	switch spec.kind {
	case setterPtr:
		if val.IsNull() {
			if !fv.IsNil() {
				fv.SetZero()
			}
			return nil
		}
		if fv.IsNil() {
			fv.Set(reflect.New(spec.elemType))
		}
		return applyFieldSpec(fv.Elem(), val, spec.elem)
	case setterBool:
		b, err := extractBool(val)
		if err != nil {
			return err
		}
		fv.SetBool(b)
		return nil
	case setterInt:
		n, err := extractInt64(val)
		if err != nil {
			return err
		}
		if fv.OverflowInt(n) {
			return fmt.Errorf("int64 %d overflows %s", n, fv.Type())
		}
		fv.SetInt(n)
		return nil
	case setterUint:
		n, err := extractInt64(val)
		if err != nil {
			return err
		}
		if n < 0 || fv.OverflowUint(uint64(n)) {
			return fmt.Errorf("int64 %d overflows %s", n, fv.Type())
		}
		fv.SetUint(uint64(n))
		return nil
	case setterFloat:
		f, err := extractFloat64(val)
		if err != nil {
			return err
		}
		if fv.OverflowFloat(f) {
			return fmt.Errorf("float64 %g overflows %s", f, fv.Type())
		}
		fv.SetFloat(f)
		return nil
	case setterString:
		s, err := extractString(val)
		if err != nil {
			return err
		}
		fv.SetString(s)
		return nil
	case setterBytes:
		var buf []byte
		if err := scanBytesInto(val, &buf); err != nil {
			return err
		}
		fv.SetBytes(buf)
		return nil
	case setterDuration:
		d, err := extractDuration(val)
		if err != nil {
			return err
		}
		fv.SetInt(int64(d))
		return nil
	case setterUUID:
		u, err := extractUUID(val)
		if err != nil {
			return err
		}
		if ptr, ok := reflect.TypeAssert[*[16]byte](fv.Addr()); ok {
			*ptr = u
			return nil
		}
		for i := range 16 {
			fv.Index(i).SetUint(uint64(u[i]))
		}
		return nil
	case setterTime:
		t, err := extractTime(val)
		if err != nil {
			return err
		}
		if ptr, ok := reflect.TypeAssert[*time.Time](fv.Addr()); ok {
			*ptr = t
			return nil
		}
		fv.Set(reflect.ValueOf(t))
		return nil
	case setterAny:
		if val.IsNull() {
			fv.SetZero()
			return nil
		}
		v, err := recordValueToAny(val)
		if err != nil {
			return err
		}
		fv.Set(reflect.ValueOf(v))
		return nil
	case setterScanner:
		v, err := recordValueToAny(val)
		if err != nil {
			return err
		}
		if sc, ok := reflect.TypeAssert[sql.Scanner](fv.Addr()); ok {
			return sc.Scan(v)
		}
		return fmt.Errorf("%s does not implement sql.Scanner", fv.Type())
	case setterStruct:
		if val.IsNull() {
			return errors.New("cannot scan NULL into struct")
		}
		if val.Type() != record.TypeStruct {
			return fmt.Errorf("cannot scan %s into struct %s", val.Type(), fv.Type())
		}
		fields := val.StructFields()
		for i := range spec.structCols {
			t := &spec.structCols[i]
			if t.fieldIdx >= len(fields) {
				continue
			}
			subVal := walkAllocFieldPath(fv, t.path)
			if err := applyFieldSpec(subVal, fields[t.fieldIdx], &t.spec); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported struct field type %s", fv.Type())
	}
}

func setReflectValue(v reflect.Value, val record.Value) error {
	spec, err := buildFieldSpec(v.Type(), nil, nil)
	if err != nil {
		return err
	}
	return applyFieldSpec(v, val, &spec)
}
