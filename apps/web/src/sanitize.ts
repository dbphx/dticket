// Allowlist sanitizer for the event description (descriptionHtml is sanitized upstream by the catalog
// module; this is defence in depth before it touches the DOM).
const ALLOWED = new Set(['P', 'BR', 'STRONG', 'B', 'EM', 'I', 'U', 'UL', 'OL', 'LI', 'H2', 'H3', 'H4', 'A', 'BLOCKQUOTE']);
const DROP = new Set(['SCRIPT', 'STYLE', 'IFRAME', 'OBJECT', 'EMBED', 'TEMPLATE', 'NOSCRIPT', 'SVG', 'MATH', 'IMG', 'VIDEO', 'AUDIO', 'FORM', 'INPUT', 'BUTTON', 'TEXTAREA', 'SELECT']);

export function sanitizeHtml(html: string, doc: Document): DocumentFragment {
  const parsed = new DOMParser().parseFromString(`<body>${html}</body>`, 'text/html');
  const out = doc.createDocumentFragment();
  const walk = (from: Node, to: Node) => {
    for (const n of Array.from(from.childNodes)) {
      if (n.nodeType === Node.TEXT_NODE) {
        to.appendChild(doc.createTextNode(n.textContent ?? ''));
      } else if (n.nodeType === Node.ELEMENT_NODE) {
        const el = n as Element;
        if (DROP.has(el.tagName)) continue;
        if (!ALLOWED.has(el.tagName)) {
          walk(el, to); // unknown wrapper: keep its text
          continue;
        }
        const copy = doc.createElement(el.tagName.toLowerCase());
        if (el.tagName === 'A') {
          const href = el.getAttribute('href') ?? '';
          if (/^https?:\/\//i.test(href)) {
            copy.setAttribute('href', href);
            copy.setAttribute('rel', 'noopener noreferrer');
            copy.setAttribute('target', '_blank');
          }
        }
        walk(el, copy);
        to.appendChild(copy);
      }
    }
  };
  walk(parsed.body, out);
  return out;
}
