module github.com/garamsh/mvmd/lib/orchapi

go 1.26.0

require (
	github.com/garamsh/mvmd/lib/identity v0.0.0-00010101000000-000000000000
	github.com/stretchr/testify v1.12.1
)

require github.com/garamsh/sluice/sealed v0.1.0-dev.2 // indirect

require (
	github.com/garamsh/mvmd/lib/atomicfile v0.0.0-00010101000000-000000000000 // indirect
	github.com/garamsh/mvmd/lib/machineapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/wire v0.0.0-00010101000000-000000000000
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/crypto v0.60.0 // indirect
)

replace github.com/garamsh/mvmd/lib/identity => ../identity

replace github.com/garamsh/mvmd/lib/atomicfile => ../atomicfile

replace github.com/garamsh/mvmd/lib/wire => ../wire

replace github.com/garamsh/mvmd/lib/machineapi => ../machineapi
