import { describe, expect, it } from 'vitest';
import { sanitizeHtml } from '../src/sanitize.js';

const clean = (h: string) => { const d = document.createElement('div'); d.append(sanitizeHtml(h, document)); return d.innerHTML; };

describe('sanitizeHtml (allowlist)', () => {
  it('keeps simple formatting', () => {
    expect(clean('<p>Xin <strong>chào</strong> <em>bạn</em></p><ul><li>a</li></ul>')).toBe('<p>Xin <strong>chào</strong> <em>bạn</em></p><ul><li>a</li></ul>');
  });
  it('drops scripts, handlers and unknown tags (keeping their text)', () => {
    expect(clean('<p onclick="x()">hi<script>alert(1)</script></p><img src=x onerror=alert(1)><blink>t</blink>')).toBe('<p>hi</p>t');
  });
  it('keeps only http(s) links, opened safely', () => {
    expect(clean('<a href="javascript:alert(1)">x</a>')).toBe('<a>x</a>');
    expect(clean('<a href="https://dticket.vn/a" style="color:red">y</a>')).toBe('<a href="https://dticket.vn/a" rel="noopener noreferrer" target="_blank">y</a>');
  });
});
