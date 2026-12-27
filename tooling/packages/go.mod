module github.com/garamsh/mica/tooling/packages

go 1.26.0

require (
	github.com/ProtonMail/go-crypto v1.5.2
	github.com/garamsh/mica/lib/release v0.0.0-00010101000000-000000000000
	github.com/klauspost/compress v1.21.0
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/cloudflare/circl v1.6.5 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

replace github.com/garamsh/mica/lib/release => ../../lib/release
