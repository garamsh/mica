module github.com/garamsh/mvmd/lib/egressapi

go 1.26.0

require github.com/stretchr/testify v1.12.1

require go.yaml.in/yaml/v3 v3.0.5 // indirect

require github.com/garamsh/mvmd/lib/sealed v0.0.0-00010101000000-000000000000

replace github.com/garamsh/mvmd/lib/sealed => ../sealed
