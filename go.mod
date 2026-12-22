module rollcall

go 1.26.0

require github.com/ncruces/go-sqlite3 v0.39.0

require (
	github.com/ncruces/go-sqlite3-wasm/v6 v6.8.35500 // indirect
	github.com/ncruces/julianday v1.0.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

// Official GitHub mirrors, so the project builds from GitHub alone.
replace (
	golang.org/x/crypto => github.com/golang/crypto v0.60.0
	golang.org/x/sync => github.com/golang/sync v0.25.0
	golang.org/x/sys => github.com/golang/sys v0.51.0
	golang.org/x/text => github.com/golang/text v0.44.0
	lukechampine.com/adiantum => github.com/lukechampine/adiantum v1.1.1
)
