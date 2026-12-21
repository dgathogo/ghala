package fts

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const maxQueryDepth = 64

// QueryMode controls syntax strictness when parsing FTS query strings.
type QueryMode string

const (
	// ModeForgiving degrades malformed syntax into a bag-of-terms query without syntax errors.
	ModeForgiving QueryMode = "forgiving"
	// ModeStrict enforces explicit boolean, quote, parenthesis, and negation syntax.
	ModeStrict QueryMode = "strict"
)

// QueryNode is a node in a parsed FTS query AST.
type QueryNode interface {
	queryNode()
}

// TermNode matches a single normalized term (or prefix when Prefix is true).
type TermNode struct {
	Column string
	Term   string
	Prefix bool
}

func (*TermNode) queryNode() {}

// PhraseNode matches an ordered sequence of normalized terms.
type PhraseNode struct {
	Column string
	Terms  []string
}

func (*PhraseNode) queryNode() {}

// AndNode represents logical conjunction of its child clauses.
type AndNode struct {
	Children []QueryNode
}

func (*AndNode) queryNode() {}

// OrNode represents logical disjunction of its child clauses.
type OrNode struct {
	Children []QueryNode
}

func (*OrNode) queryNode() {}

// NotNode represents logical negation of its child clause inside an AndNode.
type NotNode struct {
	Child QueryNode
}

func (*NotNode) queryNode() {}

// ParseOptions configures optional parsing behaviors such as allowed column qualifiers.
type ParseOptions struct {
	Mode           QueryMode
	Tokenizer      TokenizerKind
	AllowedColumns []string
}

// ParsedQuery holds the compiled FTS query AST.
type ParsedQuery struct {
	Mode      QueryMode
	Tokenizer TokenizerKind
	Root      QueryNode
}

// IsEmpty reports whether the parsed query contains no searchable clauses.
func (q ParsedQuery) IsEmpty() bool {
	return q.Root == nil
}

// ParseQueryMode validates and normalizes a query mode string.
func ParseQueryMode(s string) (QueryMode, error) {
	switch strings.ToLower(s) {
	case string(ModeForgiving):
		return ModeForgiving, nil
	case string(ModeStrict):
		return ModeStrict, nil
	default:
		return "", fmt.Errorf("%w: %q", ErrInvalidMode, s)
	}
}

// ParseQuery parses an FTS query string with the given ParseOptions.
func ParseQuery(input string, opts ParseOptions) (ParsedQuery, error) {
	m := ModeForgiving
	if opts.Mode != "" {
		var err error
		m, err = ParseQueryMode(string(opts.Mode))
		if err != nil {
			return ParsedQuery{}, err
		}
	}
	tk := TokenizerWords
	if opts.Tokenizer != "" {
		var err error
		tk, err = ParseTokenizerKind(string(opts.Tokenizer))
		if err != nil {
			return ParsedQuery{}, err
		}
	}
	var allowed map[string]string
	if len(opts.AllowedColumns) > 0 {
		allowed = make(map[string]string, len(opts.AllowedColumns))
		for _, c := range opts.AllowedColumns {
			allowed[strings.ToLower(c)] = c
		}
	}
	return parseQueryInternal(input, m, tk, allowed)
}

// MaxQueryBytes caps the byte length accepted by ParseQuery.
const MaxQueryBytes = 1 << 20

func parseQueryInternal(
	input string,
	mode QueryMode,
	tokenizer TokenizerKind,
	allowedCols map[string]string,
) (ParsedQuery, error) {
	if len(input) > MaxQueryBytes {
		return ParsedQuery{}, fmt.Errorf("%w: query exceeds maximum size of %d bytes", ErrInvalidQuery, MaxQueryBytes)
	}
	if !utf8.ValidString(input) {
		return ParsedQuery{}, ErrInvalidUTF8
	}

	toks, err := scanQueryTokens(input, mode, allowedCols)
	if err != nil {
		return ParsedQuery{}, err
	}

	p := &queryParser{
		toks:      toks,
		mode:      mode,
		tokenizer: tokenizer,
	}
	root, err := p.parse()
	if err != nil {
		return ParsedQuery{}, err
	}

	return ParsedQuery{
		Mode:      mode,
		Tokenizer: tokenizer,
		Root:      root,
	}, nil
}

type qTokKind uint8

const (
	qtWord qTokKind = iota
	qtPhrase
	qtLParen
	qtRParen
	qtAnd
	qtOr
	qtNot
	qtMinus
	qtColScope
)

type qTok struct {
	kind   qTokKind
	raw    string
	col    string
	prefix bool
}

func scanQueryTokens(input string, mode QueryMode, allowedCols map[string]string) ([]qTok, error) {
	var toks []qTok
	i := 0
	minusPos := -1
	for i < len(input) {
		r, size := utf8.DecodeRuneInString(input[i:])
		if unicode.IsSpace(r) {
			minusPos = -1
			i += size
			continue
		}
		switch r {
		case '(':
			minusPos = -1
			toks = append(toks, qTok{kind: qtLParen})
			i++
		case ')':
			minusPos = -1
			toks = append(toks, qTok{kind: qtRParen})
			i++
		case '"':
			minusPos = -1
			phrase, next, err := scanQuotedPhrase(input, i+1, mode)
			if err != nil {
				return nil, err
			}
			toks = append(toks, qTok{kind: qtPhrase, raw: phrase})
			i = next
		case '-':
			if i+1 < len(input) {
				nr, _ := utf8.DecodeRuneInString(input[i+1:])
				if !unicode.IsSpace(nr) && nr != ')' && nr != '-' {
					toks = append(toks, qTok{kind: qtMinus})
					minusPos = i
					i++
					continue
				}
			}
			minusPos = -1
			if mode == ModeStrict {
				return nil, fmt.Errorf("%w: dangling '-'", ErrInvalidQuery)
			}
			i++
		default:
			scanned, next, err := scanWordOrCol(input, i, mode, allowedCols)
			if err != nil {
				return nil, err
			}
			if len(scanned) == 0 && mode == ModeForgiving && minusPos == i-1 &&
				len(toks) > 0 && toks[len(toks)-1].kind == qtMinus {
				toks = toks[:len(toks)-1]
			}
			minusPos = -1
			toks = append(toks, scanned...)
			i = next
		}
	}
	return toks, nil
}

func scanQuotedPhrase(input string, start int, mode QueryMode) (string, int, error) {
	var b strings.Builder
	i := start
	closed := false
	for i < len(input) {
		c := input[i]
		if c == '"' {
			closed = true
			i++
			break
		}
		if c == '\\' && i+1 < len(input) && (input[i+1] == '"' || input[i+1] == '\\') {
			b.WriteByte(input[i+1])
			i += 2
			continue
		}
		b.WriteByte(c)
		i++
	}
	if !closed && mode == ModeStrict {
		return "", 0, fmt.Errorf("%w: unclosed quote", ErrInvalidQuery)
	}
	return b.String(), i, nil
}

func scanWordOrCol(input string, start int, mode QueryMode, allowedCols map[string]string) ([]qTok, int, error) {
	end := start
	for end < len(input) {
		r, size := utf8.DecodeRuneInString(input[end:])
		if unicode.IsSpace(r) || r == '(' || r == ')' || r == '"' {
			break
		}
		end += size
	}
	chunk := input[start:end]

	if allowedCols != nil {
		if colon := strings.IndexByte(chunk, ':'); colon > 0 {
			colRaw := chunk[:colon]
			rest := chunk[colon+1:]
			canonical, ok := allowedCols[strings.ToLower(colRaw)]
			if !ok {
				if mode == ModeStrict {
					return nil, 0, fmt.Errorf("%w: unknown column %q", ErrInvalidQuery, colRaw)
				}
				return []qTok{makeWordTok(chunk)}, end, nil
			}
			if rest != "" {
				if strings.HasPrefix(rest, "-") {
					return scanColNegated(rest, canonical, input, end, mode)
				}
				wTok := makeWordTok(rest)
				wTok.col = canonical
				return []qTok{wTok}, end, nil
			}
			// Column scope before '(' or '"' (e.g. title:"foo" or title:(a OR b)).
			if end < len(input) && (input[end] == '"' || input[end] == '(') {
				return []qTok{{kind: qtColScope, col: canonical}}, end, nil
			}
			if mode == ModeStrict {
				return nil, 0, fmt.Errorf("%w: empty column qualifier %q", ErrInvalidQuery, colRaw)
			}
			return nil, end, nil
		}
	}

	switch chunk {
	case "AND":
		return []qTok{{kind: qtAnd}}, end, nil
	case "OR":
		return []qTok{{kind: qtOr}}, end, nil
	case "NOT":
		return []qTok{{kind: qtNot}}, end, nil
	}
	return []qTok{makeWordTok(chunk)}, end, nil
}

func scanColNegated(rest, canonical, input string, end int, mode QueryMode) ([]qTok, int, error) {
	afterMinus := rest[1:]
	if strings.HasPrefix(afterMinus, "-") {
		if mode == ModeStrict {
			return nil, 0, fmt.Errorf("%w: double negation is not allowed", ErrInvalidQuery)
		}
		afterMinus = strings.TrimLeft(afterMinus, "-")
	}
	if afterMinus == "" {
		if end < len(input) && (input[end] == '"' || input[end] == '(') {
			return []qTok{{kind: qtMinus}, {kind: qtColScope, col: canonical}}, end, nil
		}
		if mode == ModeStrict {
			return nil, 0, fmt.Errorf("%w: dangling '-'", ErrInvalidQuery)
		}
		return nil, end, nil
	}
	wTok := makeWordTok(afterMinus)
	wTok.col = canonical
	return []qTok{{kind: qtMinus}, wTok}, end, nil
}

func makeWordTok(raw string) qTok {
	prefix := strings.HasSuffix(raw, "*")
	if prefix {
		raw = strings.TrimRight(raw, "*")
	}
	return qTok{kind: qtWord, raw: raw, prefix: prefix}
}

type queryParser struct {
	toks      []qTok
	pos       int
	depth     int
	mode      QueryMode
	tokenizer TokenizerKind
}

func (p *queryParser) parse() (QueryNode, error) {
	if len(p.toks) == 0 {
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: empty query", ErrInvalidQuery)
		}
		return nil, nil
	}

	node, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.pos < len(p.toks) {
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: unexpected trailing token", ErrInvalidQuery)
		}
		node = p.parseRemainingForgiving(node)
	}

	node = sanitizeTopLevel(node)
	if node == nil && p.mode == ModeStrict {
		return nil, fmt.Errorf("%w: empty or purely negative query", ErrInvalidQuery)
	}
	return node, nil
}

func (p *queryParser) parseRemainingForgiving(left QueryNode) QueryNode {
	leftHasPos := hasPositiveClause(left)
	for p.pos < len(p.toks) {
		if p.toks[p.pos].kind == qtRParen {
			p.pos++
			continue
		}
		prevPos := p.pos
		rhs, err := p.parseOr()
		if p.pos == prevPos {
			p.pos++
		}
		if err != nil || rhs == nil {
			continue
		}
		rhsHasPos := hasPositiveClause(rhs)
		if left == nil {
			left = rhs
			leftHasPos = rhsHasPos
			continue
		}
		op := qtAnd
		if leftHasPos && rhsHasPos {
			op = qtOr
			leftHasPos = leftHasPos && rhsHasPos
		} else {
			leftHasPos = leftHasPos || rhsHasPos
		}
		left = combineNodes(op, left, rhs)
	}
	return left
}

func (p *queryParser) peek() (qTok, bool) {
	if p.pos >= len(p.toks) {
		return qTok{}, false
	}
	return p.toks[p.pos], true
}

func (p *queryParser) parseOr() (QueryNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	leftHasPos := hasPositiveClause(left)

	for {
		tok, ok := p.peek()
		if !ok || tok.kind != qtOr {
			break
		}
		p.pos++
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		if right == nil {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: missing right operand for OR", ErrInvalidQuery)
			}
			continue
		}
		rightHasPos := hasPositiveClause(right)
		if left == nil {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: missing left operand for OR", ErrInvalidQuery)
			}
			left = right
			leftHasPos = rightHasPos
			continue
		}
		if p.mode == ModeStrict && (!leftHasPos || !rightHasPos) {
			return nil, fmt.Errorf("%w: OR branch cannot be purely negative", ErrInvalidQuery)
		}
		left = combineOr(left, right)
		leftHasPos = leftHasPos && rightHasPos
	}
	return left, nil
}

func (p *queryParser) parseAnd() (QueryNode, error) {
	left, err := p.parseNot()
	if err != nil {
		return nil, err
	}
	leftHasPos := hasPositiveClause(left)

	for {
		tok, ok := p.peek()
		if !ok || tok.kind == qtOr || tok.kind == qtRParen {
			break
		}
		explicitAnd := false
		if tok.kind == qtAnd {
			explicitAnd = true
			p.pos++
		}
		right, err := p.parseNot()
		if err != nil {
			return nil, err
		}
		if right == nil {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: missing operand after AND", ErrInvalidQuery)
			}
			continue
		}
		rightHasPos := hasPositiveClause(right)
		if left == nil {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: unexpected leading AND", ErrInvalidQuery)
			}
			left = right
			leftHasPos = rightHasPos
			continue
		}
		op := qtAnd
		if p.mode == ModeForgiving && !explicitAnd && leftHasPos && rightHasPos {
			op = qtOr
			leftHasPos = leftHasPos && rightHasPos
		} else {
			leftHasPos = leftHasPos || rightHasPos
		}
		left = combineNodes(op, left, right)
	}
	return left, nil
}

func (p *queryParser) parseNot() (QueryNode, error) {
	var tok qTok
	for {
		var ok bool
		tok, ok = p.peek()
		if !ok {
			return nil, nil
		}
		if tok.kind == qtAnd || tok.kind == qtOr {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: unexpected operator", ErrInvalidQuery)
			}
			p.pos++
			continue
		}
		break
	}

	if tok.kind == qtNot || tok.kind == qtMinus {
		p.pos++
		if p.mode == ModeStrict {
			if next, ok := p.peek(); ok && (next.kind == qtNot || next.kind == qtMinus) {
				return nil, fmt.Errorf("%w: double negation is not allowed", ErrInvalidQuery)
			}
		}
		child, err := p.parsePrimary()
		if err != nil {
			return nil, err
		}
		negated := true
		for {
			nn, isNot := child.(*NotNode)
			if !isNot {
				break
			}
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: double negation is not allowed", ErrInvalidQuery)
			}
			negated = !negated
			child = nn.Child
		}
		if child == nil {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: missing negation operand", ErrInvalidQuery)
			}
			return nil, nil
		}
		if negated && p.mode == ModeStrict && containsNotNode(child) {
			return nil, fmt.Errorf("%w: nested negation is not allowed", ErrInvalidQuery)
		}
		if !negated {
			return child, nil
		}
		return &NotNode{Child: child}, nil
	}
	return p.parsePrimary()
}

func containsNotNode(n QueryNode) bool {
	switch node := n.(type) {
	case *NotNode:
		return true
	case *AndNode:
		return slices.ContainsFunc(node.Children, containsNotNode)
	case *OrNode:
		return slices.ContainsFunc(node.Children, containsNotNode)
	default:
		return false
	}
}

func (p *queryParser) parsePrimary() (QueryNode, error) {
	col := ""
	if tok, ok := p.peek(); ok && tok.kind == qtColScope {
		col = tok.col
		p.pos++
	}

	tok, ok := p.peek()
	if !ok {
		return nil, nil
	}
	switch tok.kind {
	case qtLParen:
		return p.parseParenGroup(col)
	case qtRParen:
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: unexpected ')'", ErrInvalidQuery)
		}
		p.pos++
		return nil, nil
	case qtWord:
		p.pos++
		c := tok.col
		if c == "" {
			c = col
		}
		return p.buildWordNode(tok.raw, c, tok.prefix)
	case qtPhrase:
		p.pos++
		return p.buildPhraseNode(tok.raw, col)
	default:
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: unexpected token", ErrInvalidQuery)
		}
		return nil, nil
	}
}

func (p *queryParser) parseParenGroup(col string) (QueryNode, error) {
	if p.depth >= maxQueryDepth {
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: query nesting exceeds max depth %d", ErrInvalidQuery, maxQueryDepth)
		}
		p.pos++
		return nil, nil
	}
	p.pos++ // consume '('
	p.depth++
	inner, err := p.parseOr()
	p.depth--
	if err != nil {
		return nil, err
	}
	if tok, ok := p.peek(); ok && tok.kind == qtRParen {
		p.pos++
	} else if p.mode == ModeStrict {
		return nil, fmt.Errorf("%w: unclosed '('", ErrInvalidQuery)
	}
	if inner == nil {
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: empty parentheses", ErrInvalidQuery)
		}
		return nil, nil
	}
	if col != "" {
		applyColumnScope(inner, col)
	}
	return inner, nil
}

func (p *queryParser) buildWordNode(raw, col string, prefix bool) (QueryNode, error) {
	if p.tokenizer == TokenizerTrigram {
		terms := sortedTrigramsValid(raw)
		if len(terms) == 0 {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: trigram term %q has fewer than 3 runes", ErrInvalidQuery, raw)
			}
			return nil, nil
		}
		return trigramTermsNode(terms, col), nil
	}

	ft, err := TokenizeWords(raw)
	if err != nil {
		return nil, err
	}
	if len(ft.Tokens) == 0 {
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: empty or punctuation-only term %q", ErrInvalidQuery, raw)
		}
		return nil, nil
	}
	if len(ft.Tokens) == 1 {
		return &TermNode{Column: col, Term: ft.Tokens[0].Term, Prefix: prefix}, nil
	}
	children := make([]QueryNode, len(ft.Tokens))
	for i, tok := range ft.Tokens {
		children[i] = &TermNode{
			Column: col,
			Term:   tok.Term,
			Prefix: prefix && i == len(ft.Tokens)-1,
		}
	}
	return &AndNode{Children: children}, nil
}

func (p *queryParser) buildPhraseNode(raw, col string) (QueryNode, error) {
	if p.tokenizer == TokenizerTrigram {
		terms := sortedTrigramsValid(raw)
		if len(terms) == 0 {
			if p.mode == ModeStrict {
				return nil, fmt.Errorf("%w: trigram phrase %q has fewer than 3 runes", ErrInvalidQuery, raw)
			}
			return nil, nil
		}
		return trigramTermsNode(terms, col), nil
	}

	ft, err := TokenizeWords(raw)
	if err != nil {
		return nil, err
	}
	if len(ft.Tokens) == 0 {
		if p.mode == ModeStrict {
			return nil, fmt.Errorf("%w: empty phrase", ErrInvalidQuery)
		}
		return nil, nil
	}
	if len(ft.Tokens) == 1 {
		return &TermNode{Column: col, Term: ft.Tokens[0].Term}, nil
	}
	terms := make([]string, len(ft.Tokens))
	for i, tok := range ft.Tokens {
		terms[i] = tok.Term
	}
	return &PhraseNode{Column: col, Terms: terms}, nil
}

func trigramTermsNode(terms []string, col string) QueryNode {
	if len(terms) == 1 {
		return &TermNode{Column: col, Term: terms[0]}
	}
	children := make([]QueryNode, len(terms))
	for i, term := range terms {
		children[i] = &TermNode{Column: col, Term: term}
	}
	return &AndNode{Children: children}
}

func combineNodes(op qTokKind, left, right QueryNode) QueryNode {
	if op == qtOr {
		return combineOr(left, right)
	}
	return combineAnd(left, right)
}

func combineAnd(left, right QueryNode) QueryNode {
	var children []QueryNode
	if a, ok := left.(*AndNode); ok {
		children = a.Children
	} else {
		children = []QueryNode{left}
	}
	if a, ok := right.(*AndNode); ok {
		children = append(children, a.Children...)
	} else {
		children = append(children, right)
	}
	return &AndNode{Children: children}
}

func combineOr(left, right QueryNode) QueryNode {
	var children []QueryNode
	if o, ok := left.(*OrNode); ok {
		children = o.Children
	} else {
		children = []QueryNode{left}
	}
	if o, ok := right.(*OrNode); ok {
		children = append(children, o.Children...)
	} else {
		children = append(children, right)
	}
	return &OrNode{Children: children}
}

func applyColumnScope(n QueryNode, col string) {
	switch node := n.(type) {
	case *TermNode:
		if node.Column == "" {
			node.Column = col
		}
	case *PhraseNode:
		if node.Column == "" {
			node.Column = col
		}
	case *NotNode:
		applyColumnScope(node.Child, col)
	case *AndNode:
		for _, c := range node.Children {
			applyColumnScope(c, col)
		}
	case *OrNode:
		for _, c := range node.Children {
			applyColumnScope(c, col)
		}
	}
}

func hasPositiveClause(n QueryNode) bool {
	switch node := n.(type) {
	case *TermNode, *PhraseNode:
		return true
	case *NotNode:
		return false
	case *AndNode:
		return slices.ContainsFunc(node.Children, hasPositiveClause)
	case *OrNode:
		for _, c := range node.Children {
			if !hasPositiveClause(c) {
				return false
			}
		}
		return len(node.Children) > 0
	default:
		return false
	}
}

// sanitizeTopLevel removes any standalone negative clauses or negative-only Or branches.
func sanitizeTopLevel(n QueryNode) QueryNode {
	switch node := n.(type) {
	case *TermNode, *PhraseNode:
		return node
	case *NotNode:
		return nil
	case *AndNode:
		kept := make([]QueryNode, 0, len(node.Children))
		hasPos := false
		for _, c := range node.Children {
			if nn, isNeg := c.(*NotNode); isNeg {
				if clean := sanitizeNotChild(nn.Child); clean != nil {
					kept = append(kept, &NotNode{Child: clean})
				}
				continue
			}
			if sc := sanitizeTopLevel(c); sc != nil {
				kept = append(kept, sc)
				hasPos = true
			}
		}
		if !hasPos {
			return nil
		}
		if len(kept) == 1 {
			return kept[0]
		}
		return &AndNode{Children: kept}
	case *OrNode:
		kept := make([]QueryNode, 0, len(node.Children))
		for _, c := range node.Children {
			if sc := sanitizeTopLevel(c); sc != nil {
				kept = append(kept, sc)
			}
		}
		if len(kept) == 0 {
			return nil
		}
		if len(kept) == 1 {
			return kept[0]
		}
		return &OrNode{Children: kept}
	default:
		return nil
	}
}

func sanitizeNotChild(n QueryNode) QueryNode {
	switch node := n.(type) {
	case *TermNode, *PhraseNode:
		return node
	case *NotNode:
		return nil
	case *AndNode:
		kept := make([]QueryNode, 0, len(node.Children))
		for _, c := range node.Children {
			if sc := sanitizeNotChild(c); sc != nil {
				kept = append(kept, sc)
			}
		}
		if len(kept) == 0 {
			return nil
		}
		if len(kept) == 1 {
			return kept[0]
		}
		return &AndNode{Children: kept}
	case *OrNode:
		kept := make([]QueryNode, 0, len(node.Children))
		for _, c := range node.Children {
			if sc := sanitizeNotChild(c); sc != nil {
				kept = append(kept, sc)
			}
		}
		if len(kept) == 0 {
			return nil
		}
		if len(kept) == 1 {
			return kept[0]
		}
		return &OrNode{Children: kept}
	default:
		return nil
	}
}
