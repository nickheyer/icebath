package images

import (
	"strings"
	"testing"
)

func TestSafeSVG(t *testing.T) {
	cases := []struct {
		name    string
		svg     string
		wantErr bool
	}{
		{
			name: "plain SVG with fragment and data-URI raster image",
			svg: `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="200" height="200">
				<defs><linearGradient id="g"/></defs>
				<rect width="200" height="200" fill="url(#g)"/>
				<image xlink:href="data:image/png;base64,iVBORw0KGgo=" width="10" height="10"/>
			</svg>`,
		},
		{
			name:    "external file href",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="200" height="200"><image href="file:///etc/hostname" width="200" height="200"/></svg>`,
			wantErr: true,
		},
		{
			name:    "external xlink href",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="200" height="200"><image xlink:href="/etc/passwd" width="200" height="200"/></svg>`,
			wantErr: true,
		},
		{
			name:    "DOCTYPE entity declaration",
			svg:     `<!DOCTYPE svg [<!ENTITY x SYSTEM "file:///etc/hostname">]><svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"/>`,
			wantErr: true,
		},
		{
			name:    "script element",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><script>alert(1)</script></svg>`,
			wantErr: true,
		},
		{
			name:    "xinclude element",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" xmlns:xi="http://www.w3.org/2001/XInclude" width="10" height="10"><xi:include href="file:///etc/hostname"/></svg>`,
			wantErr: true,
		},
		{
			name:    "style element with @import",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>@import url("file:///etc/hostname");</style></svg>`,
			wantErr: true,
		},
		{
			name:    "style element with escaped @import",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>@\69mport "file:///etc/hostname";</style></svg>`,
			wantErr: true,
		},
		{
			name:    "style attribute with escaped external url",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect style="fill:\75\72\6c(file:///etc/hostname)"/></svg>`,
			wantErr: true,
		},
		{
			name:    "escaped url function with a quoted external reference",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect style="fill:\75rl( &quot;https://evil.example/x&quot; )"/></svg>`,
			wantErr: true,
		},
		{
			name:    "nested SVG data URI",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><image href="data:image/svg+xml;base64,PHN2Zy8+"/></svg>`,
			wantErr: true,
		},
		{
			name:    "oversized pixel canvas",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="40000" height="40000"/>`,
			wantErr: true,
		},
		{
			name:    "oversized inch canvas at 96 dpi",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="500in" height="500in"/>`,
			wantErr: true,
		},
		{
			name:    "oversized viewBox without width or height",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 20000 20000"/>`,
			wantErr: true,
		},
		{
			name:    "CSS string containing comment opener does not hide external url",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>a { content: "/*"; background: url(https://evil.example/x); }</style></svg>`,
			wantErr: true,
		},
		{
			name:    "comment opener inside an unquoted url body does not hide a later external url",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>p { fill: url(#ok/*) } q { fill: url(https://evil.example/x) } /* */)</style></svg>`,
			wantErr: true,
		},
		{
			name:    "comment between an identifier and url does not hide the reference",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>a { background: x/**/url(https://evil.example/x); }</style></svg>`,
			wantErr: true,
		},
		{
			name:    "string ended by a newline does not hide the next declaration",
			svg:     "<svg xmlns=\"http://www.w3.org/2000/svg\" width=\"10\" height=\"10\"><style>a { content: \"x\n; background: url(https://evil.example/x); }</style></svg>",
			wantErr: true,
		},
		{
			name: "comment splitting url( is no reference",
			svg:  `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>a { background: u/*x*/rl(https://evil.example/x); }</style></svg>`,
		},
		{
			name:    "malformed unquoted url",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><rect fill="url(https://evil.example/x y)"/></svg>`,
			wantErr: true,
		},
		{
			name:    "src function with an external reference",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>@font-face { font-family: f; src: src("https://evil.example/f.woff"); }</style></svg>`,
			wantErr: true,
		},
		{
			name:    "image-set candidate string with an external reference",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>a { background-image: image-set("https://evil.example/x.png" 1x); }</style></svg>`,
			wantErr: true,
		},
		{
			name: "namespace URI and quoted fragment references",
			svg:  `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>@namespace svg url(http://www.w3.org/2000/svg); svg|rect { fill: url( "#g" ); }</style></svg>`,
		},
		{
			name:    "viewBox with zero height leaves a too-wide declared width",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 0" width="999999999"/>`,
			wantErr: true,
		},
		{
			name:    "root inline style oversized dimensions rejected",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100" style="width:99999px;height:99999px"/>`,
			wantErr: true,
		},
		{
			name: "root inline style responsive percentage and auto allowed",
			svg:  `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100" style="width:100%;height:auto"/>`,
		},
		{
			name:    "stylesheet rule sizing the root",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><style>svg { width: 99999px; height: 99999px; }</style></svg>`,
			wantErr: true,
		},
		{
			name:    "stylesheet class rule matching the root inside @media",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" class="icon big" viewBox="0 0 10 10"><style>@media all { .big { width: 99999px; height: 99999px } }</style></svg>`,
			wantErr: true,
		},
		{
			name: "stylesheet rules that cannot select the root",
			svg: `<svg xmlns="http://www.w3.org/2000/svg" class="icon" width="10" height="10"><style>svg rect { width: 99999px; height: 99999px }
				rect, .other, #elsewhere, svg::before { width: 99999px; height: 99999px }</style><rect/></svg>`,
		},
		{
			name: "important root style outranks important stylesheet rules",
			svg: `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10" style="width:10px!important;height:10px!important"><style>svg {
				width: 99999px !important; height: 99999px !important }</style></svg>`,
		},
		{
			name:    "important stylesheet rules outrank the root style",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10" style="width:10px;height:10px"><style>svg { width: 99999px !important; height: 99999px !important }</style></svg>`,
			wantErr: true,
		},
		{
			name:    "repeated root style declarations keep the important size",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10" style="width:99999px!important;height:99999px!important;width:1px;height:1px"/>`,
			wantErr: true,
		},
		{
			name:    "minimum size on the root",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10" style="min-width:99999px;min-height:99999px"/>`,
			wantErr: true,
		},
		{
			name:    "em size scaled by the root font size attribute",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" font-size="327" width="100em" height="100em"/>`,
			wantErr: true,
		},
		{
			name:    "em size scaled by the root font size in a stylesheet",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1" style="width:100em;height:100em"><style>:root { font: bold 327px serif }</style></svg>`,
			wantErr: true,
		},
		{
			name:    "oversized attribute beside a size only a renderer can resolve",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="999999999" height="10" style="width:calc(10px);height:10px"/>`,
			wantErr: true,
		},
		{
			name:    "stylesheet nested too deeply to follow",
			svg:     `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"><style>` + strings.Repeat("@media all{", 40) + `svg{width:1px}` + strings.Repeat("}", 40) + `</style></svg>`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := SafeSVG([]byte(tc.svg))
			if tc.wantErr && err == nil {
				t.Fatalf("SafeSVG accepted %s, want error", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("SafeSVG rejected %s: %v", tc.name, err)
			}
		})
	}
}

// TestInspectSVGReportsWhetherTheCanvasIsDeclared verifies that InspectSVG reports an SVG whose renderer sizes the canvas to the drawing
// as unsized, so it is drawn at a bounded size, and one with absolute sides or a usable viewBox as sized.
func TestInspectSVGReportsWhetherTheCanvasIsDeclared(t *testing.T) {
	for _, c := range []struct {
		name, svg string
		sized     bool
	}{
		{"absolute width and height", `<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24"/>`, true},
		{"viewBox only", `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24"/>`, true},
		{"width with viewBox", `<svg xmlns="http://www.w3.org/2000/svg" width="48" viewBox="0 0 24 12"/>`, true},
		{"percentages with viewBox", `<svg xmlns="http://www.w3.org/2000/svg" width="100%" height="100%" viewBox="0 0 1920 1080"/>`, true},
		{"no size at all", `<svg xmlns="http://www.w3.org/2000/svg"><rect width="32000" height="32000"/></svg>`, false},
		{"width without height or viewBox", `<svg xmlns="http://www.w3.org/2000/svg" width="300"><rect width="10" height="32000"/></svg>`, false},
		{"percentages without viewBox", `<svg xmlns="http://www.w3.org/2000/svg" width="100%" height="100%"/>`, false},
		{"viewBox with zero height", `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 0" width="99999999"/>`, false},
		{"root style size a renderer may ignore", `<svg xmlns="http://www.w3.org/2000/svg" style="width:100px;height:100px"/>`, false},
		{"size only a renderer can resolve", `<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10" style="width:calc(99999px);height:10px"/>`, false},
		{"viewport unit on the root", `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10" style="width:100vw"/>`, false},
		{"variable size in a stylesheet", `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 10 10"><style>svg { height: var(--tall) }</style></svg>`, false},
		{"attribute relative to a font size only a renderer can resolve", `<svg xmlns="http://www.w3.org/2000/svg" width="2em" height="2em" style="font-size:calc(1px * 9)"/>`, false},
	} {
		sized, err := InspectSVG([]byte(c.svg))
		if err != nil || sized != c.sized {
			t.Errorf("%s: InspectSVG = %v, %v, want %v, nil", c.name, sized, err, c.sized)
		}
	}
}

// TestCSSTokensReadLikeRenderers verifies the tokenizer on the constructs that decide what a renderer fetches: comments, escapes,
// strings ended by a newline, and unquoted url bodies.
func TestCSSTokensReadLikeRenderers(t *testing.T) {
	kinds := func(raw string) []cssKind {
		var out []cssKind
		for _, tok := range cssTokens(raw) {
			out = append(out, tok.kind)
		}
		return out
	}
	tokens := cssTokens(`url(#a/*)x/**/\75rl("b")`)
	if len(tokens) < 3 || tokens[0].kind != cssURL || tokens[0].value != "#a/*" || tokens[1].kind != cssIdent || tokens[1].value != "x" ||
		tokens[2].kind != cssFunction || tokens[2].value != "url" {
		t.Fatalf("cssTokens(url body, escaped function) = %+v", tokens)
	}
	if got := kinds("u/**/rl(x)"); len(got) != 4 || got[0] != cssIdent || got[1] != cssFunction || got[2] != cssIdent || got[3] != cssCloseParen {
		t.Errorf("comment inside an identifier = %v, want ident, function, ident, close paren", got)
	}
	if got := cssTokens("\"a\nb\""); len(got) < 1 || got[0].kind != cssBadString || got[0].value != "a" {
		t.Errorf("string ended by a newline = %+v, want a bad string holding a", got)
	}
	if got := cssTokens(`1e3px 50% -.5 +2`); len(got) != 7 || got[0].kind != cssDimension || got[0].number != 1000 || got[0].unit != "px" ||
		got[2].kind != cssPercentage || got[2].number != 50 || got[4].number != -0.5 || got[6].number != 2 {
		t.Errorf("numbers = %+v", got)
	}
	if got := cssTokens(`{ ( ] ) }`); got[0].span != 8 || got[2].span != 4 {
		t.Errorf("block spans = %d and %d, want 8 and 4 (the stray ] closes nothing)", got[0].span, got[2].span)
	}
}
