package salad

import (
	"net/url"
	"slices"
	"strings"
)

// checkLinks validates every link in a resolved document.
func (r *resolver) checkLinks(n Node, sc scope) (Node, error) {
	checked := r.walkLinks(n, sc)
	if len(r.linkErrs) == 0 {
		return checked, nil
	}

	return nil, Group(n.Loc(), "document has unresolved links", r.linkErrs...)
}

// walkLinks descends a resolved tree, checking references as it goes.
func (r *resolver) walkLinks(n Node, sc scope) Node {
	switch v := n.(type) {
	case *MapNode:
		return r.walkLinksMap(v, sc)
	case *SeqNode:
		return r.walkLinksSeq(v, sc)
	default:
		return n
	}
}

// walkLinksSeq checks every item of a sequence.
func (r *resolver) walkLinksSeq(s *SeqNode, sc scope) Node {
	items := make([]Node, 0, s.Len())
	for _, item := range s.Items() {
		items = append(items, r.walkLinks(item, sc))
	}

	return NewSeqNode(s.Loc(), items)
}

// walkLinksMap checks every field of an object.
func (r *resolver) walkLinksMap(m *MapNode, sc scope) Node {
	sc = applyExplicitContext(m, sc)
	child := sc.child()

	for _, field := range sc.ctx.identifierFields() {
		if id, ok := AsString(nodeOrNil(m, field)); ok {
			child = child.rebase(id)
		}
	}

	out := make([]MapEntry, 0, m.Len())

	for key, val := range m.All() {
		term := sc.ctx.termOf(key)
		out = append(out, MapEntry{Key: key, Value: r.checkField(key, term, val, child)})
	}

	return NewMapNode(m.Loc(), out)
}

// checkField checks one field's value, honoring noLinkCheck and identity.
func (r *resolver) checkField(field string, term *TermDef, val Node, sc scope) Node {
	if term.NoLinkCheck {
		return val
	}

	if !term.isURLField() || term.Identity {
		return r.walkLinks(val, sc)
	}

	if s, ok := AsString(val); ok {
		return NewStringNode(val.Loc(), r.checkLink(field, term, s, val.Loc(), sc))
	}

	seq, ok := AsSeq(val)
	if !ok {
		return r.walkLinks(val, sc)
	}

	items := make([]Node, 0, seq.Len())

	for _, item := range seq.Items() {
		s, isStr := AsString(item)
		if !isStr {
			items = append(items, r.walkLinks(item, sc))

			continue
		}

		items = append(items, NewStringNode(item.Loc(), r.checkLink(field, term, s, item.Loc(), sc)))
	}

	return NewSeqNode(seq.Loc(), items)
}

// checkLink resolves and validates one reference.
func (r *resolver) checkLink(field string, term *TermDef, link string, loc SourceLine, sc scope) string {
	if link == "" || isTemplate(link) || r.isKnown(link, term, sc) {
		return link
	}

	if term.ScopedRef && !hasScheme(link) {
		resolved, err := r.searchScopes(field, term, link, loc, sc)
		if err != nil {
			r.linkErrs = append(r.linkErrs, err)

			return link
		}

		return resolved
	}

	if r.isLoaded(dropFragment(link)) {
		return r.checkLoadedLink(field, link, loc)
	}

	exists, err := r.fetcher.Exists(link)
	if err != nil {
		r.linkErrs = append(r.linkErrs,
			Wrapf(loc, err, "field %q contains a reference to %q that cannot be checked: %s", field, link, err))

		return link
	}

	if exists {
		return link
	}

	r.linkErrs = append(r.linkErrs, Errorf(loc, "field %q contains an undefined reference to %q", field, link))

	return link
}

// checkLoadedLink checks a link into a document already loaded, without the fetcher: the document itself
// exists, and a fragment of it that isKnown did not find names something it does not declare.
func (r *resolver) checkLoadedLink(field, link string, loc SourceLine) string {
	if strings.Contains(link, "#") {
		r.linkErrs = append(r.linkErrs, Errorf(loc, "field %q contains an undefined reference to %q", field, link))
	}

	return link
}

// isLoaded reports whether doc is the document being resolved or one this run loaded.
func (r *resolver) isLoaded(doc string) bool {
	if doc == r.rootDoc {
		return true
	}

	_, loaded := r.docs[doc]

	return loaded
}

// isKnown reports whether a reference is defined in the document or vocabulary.
func (r *resolver) isKnown(link string, term *TermDef, sc scope) bool {
	if _, ok := r.idx[link]; ok {
		return true
	}

	if _, ok := sc.ctx.vocabTermFor(link); ok {
		return true
	}

	if term.IsVocabField() && sc.ctx.hasVocabTerm(link) {
		return true
	}

	return r.inDeclaredNamespace(link)
}

// searchScopes resolves a relative reference by searching successive parent scopes.
func (r *resolver) searchScopes(field string, term *TermDef, link string, loc SourceLine, sc scope) (string, *Error) {
	base, err := url.Parse(sc.base)
	if err != nil {
		return "", Errorf(loc, "field %q: cannot search for %q relative to %q: %s", field, link, sc.base, err)
	}

	segments := fragmentSegments(base.Fragment)
	for n := term.RefScope; n > 0 && len(segments) > 0; n-- {
		segments = segments[:len(segments)-1]
	}

	tried := make([]string, 0, len(segments)+1)

	for {
		candidate := withFragment(base, strings.Join(append(slices.Clone(segments), link), "/"))
		tried = append(tried, candidate)

		if _, ok := r.idx[candidate]; ok {
			return candidate, nil
		}

		if len(segments) == 0 {
			break
		}

		segments = segments[:len(segments)-1]
	}

	return "", Errorf(loc, "field %q references an unknown identifier %q; tried %s",
		field, link, strings.Join(tried, ", "))
}

// fragmentSegments splits a URI fragment into its "/"-separated scope segments.
func fragmentSegments(fragment string) []string {
	if fragment == "" {
		return make([]string, 0)
	}

	return strings.Split(fragment, "/")
}

// withFragment renders base with a different fragment identifier.
func withFragment(base *url.URL, fragment string) string {
	out := *base
	out.RawFragment = ""
	out.Fragment = fragment

	if out.Path == "" && out.Opaque == "" {
		out.Path = "/"
	}

	return out.String()
}
