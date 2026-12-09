package schemadump

import "strings"

// boolNode is one parenthesised group of an expression: text runs and child groups, in order.
type boolNode struct {
	items []boolItem
}

type boolItem struct {
	text  string    // when child == nil
	child *boolNode // a "( … )" group
}

// parseGroups splits s into text and parenthesised groups, ignoring parentheses inside '…' literals and "…"
// identifiers. ok is false when the parentheses do not balance (s is then left alone).
func parseGroups(s string) (root *boolNode, ok bool) {
	root = &boolNode{}
	stack := []*boolNode{root}
	var text strings.Builder
	flush := func() {
		if text.Len() > 0 {
			top := stack[len(stack)-1]
			top.items = append(top.items, boolItem{text: text.String()})
			text.Reset()
		}
	}
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote != 0:
			text.WriteByte(ch)
			if ch == quote {
				quote = 0
			}
		case ch == '\'' || ch == '"':
			quote = ch
			text.WriteByte(ch)
		case ch == '(':
			flush()
			n := &boolNode{}
			top := stack[len(stack)-1]
			top.items = append(top.items, boolItem{child: n})
			stack = append(stack, n)
		case ch == ')':
			if len(stack) == 1 {
				return nil, false
			}
			flush()
			stack = stack[:len(stack)-1]
		default:
			text.WriteByte(ch)
		}
	}
	flush()
	return root, quote == 0 && len(stack) == 1
}

// chainOp is n's operator when n is exactly "(g) OP (g) OP … (g)" with one operator OR or AND, else "".
func (n *boolNode) chainOp() string {
	if len(n.items) < 3 || len(n.items)%2 == 0 {
		return ""
	}
	op := ""
	for i, it := range n.items {
		if i%2 == 0 {
			if it.child == nil {
				return ""
			}
			continue
		}
		if it.child != nil || (it.text != " OR " && it.text != " AND ") || (op != "" && it.text != op) {
			return ""
		}
		op = it.text
	}
	return op
}

// flatten inlines, bottom-up, every child chain of the same operator as its parent chain: ((a OR b) OR c) →
// (a OR b OR c). OR and AND are associative and evaluate left to right either way, so meaning is unchanged.
func (n *boolNode) flatten() {
	for _, it := range n.items {
		if it.child != nil {
			it.child.flatten()
		}
	}
	op := n.chainOp()
	if op == "" {
		return
	}
	var out []boolItem
	for i, it := range n.items {
		if i%2 == 0 && it.child.chainOp() == op {
			out = append(out, it.child.items...)
			continue
		}
		out = append(out, it)
	}
	n.items = out
}

func (n *boolNode) write(b *strings.Builder) {
	for _, it := range n.items {
		if it.child == nil {
			b.WriteString(it.text)
			continue
		}
		b.WriteByte('(')
		it.child.write(b)
		b.WriteByte(')')
	}
}

// flattenBoolChains prints line's nested same-operator boolean chains flat. A row comparison such as
// (OLD.a, OLD.b) IS DISTINCT FROM (NEW.a, NEW.b) is stored as left-nested ORs, which pg_dump prints with the
// nesting, while re-parsing that text yields one flat OR: the legacy database and a baseline restored from its
// dump hold the same expression in two shapes.
func flattenBoolChains(line string) string {
	root, ok := parseGroups(line)
	if !ok {
		return line
	}
	root.flatten()
	var b strings.Builder
	root.write(&b)
	return b.String()
}
