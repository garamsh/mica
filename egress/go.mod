module github.com/garamsh/mvmd/egress

go 1.26.0

replace (
	github.com/garamsh/mvmd/lib/atomicfile => ../lib/atomicfile
	github.com/garamsh/mvmd/lib/egressapi => ../lib/egressapi
	github.com/garamsh/mvmd/lib/sealed => ../lib/sealed
	github.com/garamsh/mvmd/lib/wire => ../lib/wire
)

require (
	github.com/garamsh/mvmd/lib/atomicfile v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/egressapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/sealed v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/wire v0.0.0-00010101000000-000000000000
	github.com/stretchr/testify v1.12.1
)

require go.yaml.in/yaml/v3 v3.0.5 // indirect
