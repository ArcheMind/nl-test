module github.com/ArcheMind/nl-test

go 1.26.0

require gopkg.in/yaml.v3 v3.0.1

require (
	github.com/ArcheMind/sessionman v0.22.3-0.20261128110022-0f6ac486ac14
	github.com/ArcheMind/sessionman-protocol/go v0.5.1-0.20261127114608-b54b53e3fa6e // indirect
	github.com/dustin/go-humanize v1.0.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/mattn/go-isatty v0.0.20 // indirect
	github.com/ncruces/go-strftime v0.1.9 // indirect
	github.com/pelletier/go-toml/v2 v2.2.4 // indirect
	github.com/remyoudompheng/bigfft v0.0.0-20230129092748-24d4a6f8daec // indirect
	golang.org/x/exp v0.0.0-20250620022241-b7579e27df2b // indirect
	golang.org/x/sys v0.49.0 // indirect
	modernc.org/libc v1.66.10 // indirect
	modernc.org/mathutil v1.7.1 // indirect
	modernc.org/memory v1.11.0 // indirect
	modernc.org/sqlite v1.39.1 // indirect
)

replace github.com/ArcheMind/sessionman => ../sessionman
