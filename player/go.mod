module github.com/SyngUp/amcore-hiro-go/player

go 1.27.5

require (
	github.com/Eyevinn/mp4ff v0.64.0
	github.com/SyngUp/amcore-hiro-go v1.34.0
	github.com/ebitengine/purego v0.11.1
	github.com/egoist/mygo v1.0.0-beta.14.0.20261218055436-803ebeeab94e
	github.com/tphakala/go-flac v1.5.0
	github.com/tphakala/go-mp3 v0.4.0
)

// Native and browser HE-AAC support. Hosts must select the same fork (see docs/migration.md).
replace github.com/egoist/mygo => github.com/LYJW131/mygo v0.0.0-20261219035934-c62117e5bcf0

require (
	github.com/tphakala/go-aac v0.7.1 // indirect
	github.com/tphakala/simd v1.16.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
	golang.org/x/time v0.16.0 // indirect
)
