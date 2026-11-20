// Package htmlsafe is the server-side HTML allowlist for event descriptions (spec 01 §1.2: "đã sanitize
// (allowlist) khi lưu"). The same tag set as the buyer web's DOMParser sanitizer (apps/web/src/sanitize.ts),
// which stays as defence in depth.
package htmlsafe

import "github.com/microcosm-cc/bluemonday"

var description = func() *bluemonday.Policy {
	p := bluemonday.NewPolicy()
	p.AllowElements("p", "br", "strong", "b", "em", "i", "u", "ul", "ol", "li", "h2", "h3", "h4", "blockquote")
	p.AllowAttrs("href").OnElements("a")
	p.AllowURLSchemes("http", "https")
	p.RequireParseableURLs(true)
	p.AllowRelativeURLs(false)
	p.RequireNoReferrerOnLinks(true) // rel="noreferrer"; with AddTargetBlankToFullyQualifiedLinks also noopener
	p.AddTargetBlankToFullyQualifiedLinks(true)
	return p
}()

// Description returns the allowlisted HTML of an event description: no script, style, event handlers,
// iframes, forms, images or non-http(s) links; links open with rel="noopener noreferrer".
func Description(html string) string {
	if html == "" {
		return ""
	}
	return description.Sanitize(html)
}
