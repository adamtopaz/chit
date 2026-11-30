Third-party libraries the web app uses, copied unchanged from npm (source map
comments removed) so the hub needs no build step:

- marked 18.4.0 (MIT): lib/marked.esm.js
- DOMPurify 3.5.0 (MPL-2.0 OR Apache-2.0): dist/purify.es.mjs
- KaTeX 0.19.1 (MIT): dist/katex.mjs, dist/katex.min.css and the woff2 fonts.
  KaTeX's CSS also names .woff and .ttf fonts; browsers that support woff2 never fetch them.

Their licenses are in LICENSES.txt.
