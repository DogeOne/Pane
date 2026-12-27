// Package shared exposes the checked-in v1 schemas without duplicating
// protocol definitions or requiring network or filesystem access at runtime.
package shared

import "embed"

//go:embed protocol/*.schema.json
var Schemas embed.FS
