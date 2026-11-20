package htmlsafe

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// Event descriptions are stored and served only after this allowlist (spec 01 §1.2; round 5 I2).
func TestDescriptionDropsActiveContent(t *testing.T) {
	for _, in := range []string{
		`<script>alert(1)</script>ok`,
		`<img src=x onerror="alert(1)">ok`,
		`<a href="javascript:alert(1)">ok</a>`,
		`<a href="JaVaScRiPt:alert(1)">ok</a>`,
		`<p onclick="alert(1)" style="color:red">ok</p>`,
		`<iframe src="https://evil.example"></iframe>ok`,
		`<svg><script>alert(1)</script></svg>ok`,
		`<a href="data:text/html;base64,PHNjcmlwdD4=">ok</a>`,
		`<form action="https://evil.example"><input></form>ok`,
	} {
		out := Description(in)
		low := strings.ToLower(out)
		for _, bad := range []string{"<script", "onerror", "onclick", "javascript:", "<iframe", "<svg", "data:", "<form", "<input", "style="} {
			require.NotContains(t, low, bad, "%q → %q", in, out)
		}
		require.Contains(t, out, "ok", in)
	}
}

func TestDescriptionKeepsTheAllowlist(t *testing.T) {
	in := `<h2>Line-up</h2><p>Đêm <strong>nhạc</strong> <em>mùa thu</em><br>tại <a href="https://dticket.vn/x">đây</a></p>` +
		`<ul><li>một</li></ul><ol><li>hai</li></ol><h3>a</h3><h4>b</h4><blockquote>q</blockquote>`
	out := Description(in)
	for _, keep := range []string{"<h2>", "<p>", "<strong>", "<em>", "<br", "<ul>", "<ol>", "<li>", "<h3>", "<h4>", "<blockquote>", "Đêm"} {
		require.Contains(t, out, keep)
	}
	require.Contains(t, out, `href="https://dticket.vn/x"`)
	require.Contains(t, out, `rel="noreferrer noopener"`)
	require.NotContains(t, Description(`<a href="http://x.vn">x</a>`), "nofollow")
	require.Equal(t, "", Description(""))
}
