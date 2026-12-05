// math.js - LaTeX math rendering for message bodies (TemML -> MathML)
//
// Dialects, in tokenizer priority order (all matched before markdown's
// own rules ever see the text):
//   \[...\]    display math, may span lines
//   \(...\)    inline math
//   $$...$$    display math, may span lines
//   $...$      inline math, single line, with pandoc's currency guards
//
// Why a second marked instance: the extension must intercept math spans
// BEFORE markdown's escape rule (which would unescape \( to ( and \[ to
// [) and before the emphasis rule (which would eat the _ and * that TeX
// uses freely). The global `marked` stays untouched and keeps serving
// reasoning (CoT) content, which renders without math by design:
// long-CoT models emit formula-like text at hundreds of deltas per
// second and math adds nothing while thinking. Tool results never pass
// through marked at all (escaped pre/code), so they are excluded
// structurally.
//
// Everything is matched at the INLINE level only. Display math then
// renders inside the paragraph as <math display="block">, which is
// visually equivalent to a standalone block — and it avoids the
// paragraph-splitting risk of a block-level extension: marked uses the
// extension's start() to cut paragraphs, so a block-level start() that
// pointed at a mid-paragraph "$" would tear ordinary text into two
// paragraphs. At inline level a failed tokenizer match costs nothing.
//
// Output is MathML laid out by the browser's native math engine
// (Chromium 109+, Firefox, Safari 14.1+). Browsers without MathMLElement
// fall back to the plain global marked instance — the exact pre-math
// rendering. Rendering is memoized by (tex, displayMode): streaming
// re-parses the whole message per delta, so every completed formula must
// be a cache hit; only the formula whose delimiters just closed pays the
// (sub-millisecond) TemML parse. An unclosed $$ tail is not a token yet
// and stays visible as plain text until its closing delimiter arrives.
// Broken TeX inside closed delimiters degrades to a visible source
// snippet instead of an error.
var MathRender = (function () {
    'use strict';

    var mathmlSupported = typeof MathMLElement === 'function'
        || typeof MathMLElement === 'object';

    // ---- TeX -> MathML with memoization ----

    var CACHE = {};
    var CACHE_SIZE = 0;
    var CACHE_LIMIT = 2000; // formulas; a plain reset on overflow is fine
    // (the cache is a speedup, never a correctness dependency)

    function escHtml(s) {
        return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;');
    }

    function renderTex(tex, display) {
        var key = (display ? 'D' : 'I') + tex;
        var hit = CACHE[key];
        if (hit !== undefined) {
            return hit;
        }
        var html;
        try {
            html = temml.renderToString(tex, {
                displayMode: display,
                // throw and catch: TemML's non-throwing mode renders a
                // half-red error node; we prefer showing the source
                throwOnError: true,
                // embed the TeX source as a <semantics>/<annotation> so
                // copy-tex.js can turn selections containing formulas
                // into linear TeX on the clipboard
                annotate: true
            });
        } catch (e) {
            // Invalid TeX inside closed delimiters: keep the source
            // visible (and copyable) so the mistake can be seen and fixed
            html = '<code class="math-raw">' + escHtml(tex) + '</code>';
        }
        if (CACHE_SIZE < CACHE_LIMIT) {
            CACHE[key] = html;
            CACHE_SIZE++;
        }
        return html;
    }

    // ---- delimiters ----

    // pandoc's guards for $...$: the opening $ must be followed by a
    // non-space, the closing $ must be preceded by a non-space and must
    // not be followed by a digit. "costs $5 and $10" stays text.
    var INLINE_DOLLAR = /^\$([^\s$]|[^$\s][^$\n]*[^\s$])\$(?!\d)/;

    // first unescaped $ (an escaped \$ is markdown's literal dollar; if
    // start() pointed there the lexer could jump past its backslash)
    function dollarStart(src) {
        var i = 0;
        while (i < src.length) {
            var j = src.indexOf('$', i);
            if (j < 0) {
                return -1;
            }
            if (j > 0 && src.charAt(j - 1) === '\\') {
                i = j + 1;
                continue;
            }
            return j;
        }
        return -1;
    }

    function mathStart(src) {
        var best = src.length;
        var a = src.indexOf('\\(');
        if (a >= 0 && a < best) {
            best = a;
        }
        var b = src.indexOf('\\[');
        if (b >= 0 && b < best) {
            best = b;
        }
        var d = dollarStart(src);
        if (d >= 0 && d < best) {
            best = d;
        }
        return best < src.length ? best : -1;
    }

    var mathExtension = {
        name: 'inlineMath',
        level: 'inline',
        start: mathStart,
        tokenizer: function (src) {
            var m;
            // \[...\] — display, may span lines
            if ((m = src.match(/^\\\[([\s\S]+?)\\\]/))) {
                return {type: 'inlineMath', raw: m[0], tex: m[1], display: true};
            }
            // \(...\) — inline
            if ((m = src.match(/^\\\(([\s\S]+?)\\\)/))) {
                return {type: 'inlineMath', raw: m[0], tex: m[1], display: false};
            }
            // $$...$$ — display, may span lines; tried before $...$
            if ((m = src.match(/^\$\$([\s\S]+?)\$\$/))) {
                return {type: 'inlineMath', raw: m[0], tex: m[1], display: true};
            }
            // $...$ — inline, guarded (see INLINE_DOLLAR)
            if ((m = src.match(INLINE_DOLLAR))) {
                return {type: 'inlineMath', raw: m[0], tex: m[1], display: false};
            }
        },
        renderer: function (token) {
            return renderTex(token.tex, token.display);
        }
    };

    var MathMarked = null;
    if (mathmlSupported && typeof marked !== 'undefined' && typeof temml !== 'undefined') {
        MathMarked = new marked.Marked();
        // match the global instance's options (messages.js sets breaks)
        MathMarked.use({breaks: true});
        MathMarked.use({extensions: [mathExtension]});
    }

    return {
        // Whether MathML rendering is active in this browser.
        supported: function () {
            return MathMarked !== null;
        },

        // Markdown + math for user/assistant bodies. Falls back to the
        // plain global marked (today's rendering) when MathML/TemML is
        // unavailable or the math pipeline itself throws.
        parse: function (text) {
            if (MathMarked === null) {
                return marked.parse(text);
            }
            try {
                return MathMarked.parse(text);
            } catch (e) {
                return marked.parse(text);
            }
        }
    };
})();
