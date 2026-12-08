module github.com/paperballs/mocktail

go 1.26.0

require (
	github.com/ettle/strcase v0.2.0
	github.com/stretchr/testify v1.12.1
	golang.org/x/mod v0.43.0
	golang.org/x/tools v0.53.0
)

require (
	go.yaml.in/yaml/v3 v3.0.5 // indirect
	golang.org/x/sync v0.25.0 // indirect
)

retract v1.0.1 // the version contains a feature, replaced with v1.1.0
