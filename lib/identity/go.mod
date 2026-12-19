module github.com/garamsh/mvmd/lib/identity

go 1.26.0

require (
	github.com/garamsh/mvmd/lib/atomicfile v0.0.0-00010101000000-000000000000
	github.com/stretchr/testify v1.12.1
	golang.org/x/crypto v0.60.0
)

require go.yaml.in/yaml/v3 v3.0.5 // indirect

replace github.com/garamsh/mvmd/lib/atomicfile => ../atomicfile

