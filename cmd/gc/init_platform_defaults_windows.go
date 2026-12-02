//go:build windows

package main

// sessionProviderRuntimeDefault is the session provider an unnamed selection
// resolves to at runtime. Windows cannot run tmux natively, so the portable
// empty city.toml selection resolves to herdr here.
const sessionProviderRuntimeDefault = "herdr"

// beadsTransportDefaultHelp is the --beads-transport help's account of the
// default.
const beadsTransportDefaultHelp = "Default direct on Windows, where bd cannot yet initialize a proxied store: bd owns the Dolt server (bd init --server), and gc stop stops it. proxied, the default elsewhere, has bd own the Dolt process and restart it on any bd read."
