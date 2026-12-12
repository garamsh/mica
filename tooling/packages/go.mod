module github.com/garamsh/mvmd/tooling/packages

go 1.26.0

replace github.com/garamsh/mvmd/lib/wire => ../../lib/wire

require (
	github.com/ProtonMail/go-crypto v1.5.2
	github.com/garamsh/mvmd/lib/wire v0.0.0-00010101000000-000000000000
	github.com/klauspost/compress v1.20.5
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/cloudflare/circl v1.6.3 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.60.0 // indirect
	golang.org/x/sys v0.50.0 // indirect
)
