module github.com/garamsh/mvmd/mvmctl

go 1.26.0

require (
	github.com/garamsh/mvmd/lib/hostapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/identity v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/iso9660 v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/layout v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/orchapi v0.0.0-00010101000000-000000000000
	github.com/spf13/cobra v1.10.2
	github.com/spf13/pflag v1.0.10
	github.com/stretchr/testify v1.12.1
	go.yaml.in/yaml/v3 v3.0.5
)

require (
	github.com/garamsh/mvmd/lib/init v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/machineapi v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/sealed v0.0.0-00010101000000-000000000000
	golang.org/x/sys v0.50.0
)

require (
	github.com/garamsh/mvmd/lib/routeapi v0.0.0-00010101000000-000000000000 // indirect
	go.yaml.in/yaml/v4 v4.0.0 // indirect
)

require (
	github.com/garamsh/mvmd/lib/atomicfile v0.0.0-00010101000000-000000000000
	github.com/garamsh/mvmd/lib/wire v0.0.0-00010101000000-000000000000
	github.com/inconshreveable/mousetrap v1.1.0 // indirect
	golang.org/x/crypto v0.60.0 // indirect
)

replace github.com/garamsh/mvmd/lib/hostapi => ../lib/hostapi

replace github.com/garamsh/mvmd/lib/identity => ../lib/identity

replace github.com/garamsh/mvmd/lib/iso9660 => ../lib/iso9660

replace github.com/garamsh/mvmd/lib/layout => ../lib/layout

replace github.com/garamsh/mvmd/lib/orchapi => ../lib/orchapi

replace github.com/garamsh/mvmd/lib/atomicfile => ../lib/atomicfile

replace github.com/garamsh/mvmd/lib/wire => ../lib/wire

replace github.com/garamsh/mvmd/lib/init => ../lib/init

replace github.com/garamsh/mvmd/lib/machineapi => ../lib/machineapi

replace github.com/garamsh/mvmd/lib/routeapi => ../lib/routeapi

replace github.com/garamsh/mvmd/lib/sealed => ../lib/sealed
