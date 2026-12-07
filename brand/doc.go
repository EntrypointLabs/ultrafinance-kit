// Package brand holds the UltraFinance identity (v2, December 2026) for every service: the mark, the lockups,
// the colours and PNG renders of the mark.
//
// # The mark
//
// Four blades on a 100 unit square. One blade is M46,46 L0,0 H66 V20 Z, turned 90 degrees three times about
// 50,50, always clockwise and never mirrored. MarkPath is all four as one path. The mark is one flat colour:
// Text (#F5F5F4) on the dark ground, Ground (#0D0D0D) on paper, white on Blue. Keep one tab (20%) of clear
// space around it and never draw it under 16 px.
//
// # Using it
//
// MarkSVG and LockupSVG return standalone SVG documents in a chosen colour, FaviconSVG one that follows the
// viewer's light or dark mode. Mail apps do not render SVG, so MarkPNG draws the mark into a PNG of any size,
// on a transparent or solid square. The brandassets command writes every file the sites and the email layout
// expect (see cmd/brandassets).
package brand
