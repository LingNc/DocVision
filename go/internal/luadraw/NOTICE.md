# LuaDraw integration provenance

The runtime, documentation index/navigation, frequency cache, standalone Lua
launcher and complex 2D/3D fixtures were ported from compare-figure 0.2.1
(MIT; see LICENSE.compare-figure). Local adaptations embed resources, share
indexes across DocVision sessions, and preserve process-group timeout cleanup.

resources.tar.gz contains the unmodified LuaDraw 3.7 `files/`, `doc/` and
README, together with compare-figure's `scripts/luadraw_runtime.lua`.
LuaDraw is by Patrick Fradin, distributed under LPPL 1.3c or later:
https://github.com/pfradin/luadraw
https://www.latex-project.org/lppl/lppl-1-3c/

Resource extraction uses a content-addressed user cache; documentation indexes
and frequently consulted excerpts are shared per DocVision project. No runtime
resource is resolved through a developer's local checkout.

The LuaDraw complex test fixtures are synthetic library coverage examples,
not document samples. Their upstream SHA-256 checks are retained.

The active drawing session imports compare-figure 0.3.1 as a normal Go module
dependency (`github.com/ai-npee/compare-figure/go v0.3.1`, checksums in
`go.mod`/`go.sum`); no upstream source tree is copied into this repository. The
published module carries library code only — it ships no `vendor/`, `docs/` or
`scripts/` tree — so the LuaDraw 3.7 and Asymptote 3.16 resources above remain
bundled here and are extracted from `resources.tar.gz` at run time, exactly as
before. Because the module is read-only to this repository, DocVision does not
patch it: the drawing compile runs the upstream engine calls with their own
per-command timeout, while the book/chapter compilers keep DocVision's
process-group timeout cleanup. The older internal runtime remains for legacy
compatibility and its established fallback/complex-geometry regressions.

The resource archive now also contains Asymptote 3.16 official documentation
and examples, its upstream license/provenance files, dependency lock, Lua helper
and LuaDraw surface-rendering note. It contains no Asymptote executable. License
and provenance files are preserved inside the extracted vendor directories;
compare-figure is MIT, LuaDraw is LPPL 1.3c or later. Asymptote resources retain
their upstream license notices; see vendor/asymptote-3.16/LICENSE and provenance.
