// Package fonts holds the one typeface the router uses, for the status display
// and for the web panel, so it is embedded once.
package fonts

import _ "embed"

// UbuntuMono is the Ubuntu Mono Regular TrueType font (Ubuntu Font Licence).
//
//go:embed UbuntuMono-Regular.ttf
var UbuntuMono []byte

// File is the name the web panel serves the font under.
const File = "UbuntuMono-Regular.ttf"
