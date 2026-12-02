package web

import "embed"

// Static contains the complete browser application. Keeping the UI embedded
// makes every ColdShelf release a single, portable executable.
//
//go:embed static/*
var Static embed.FS

// LoginPage is the LAN-mode login form, an html/template rendered by the
// server (kept outside static/ so it is never served raw).
//
//go:embed login.html
var LoginPage string
