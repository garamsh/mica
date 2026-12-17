module github.com/garamsh/mvmd/tooling/bench

go 1.26.0

require (
	github.com/garamsh/mvmd/lib/machineapi v0.0.0-00010101000000-000000000000
	github.com/stretchr/testify v1.12.1
)

require (
	github.com/garamsh/sluice/sealed v0.1.0-dev.2 // indirect
	go.yaml.in/yaml/v3 v3.0.5 // indirect
)

replace github.com/garamsh/mvmd/lib/machineapi => ../../lib/machineapi
