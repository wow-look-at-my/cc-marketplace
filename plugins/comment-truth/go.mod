module github.com/wow-look-at-my/cc-marketplace/plugins/comment-truth

go 1.26

require (
	github.com/stretchr/testify v1.11.1
	github.com/wow-look-at-my/go-containers v0.0.0
)

require (
	github.com/davecgh/go-spew v1.1.1 // indirect
	github.com/pmezard/go-difflib v1.0.0 // indirect
	gopkg.in/yaml.v3 v3.0.1 // indirect
)

godebug requires-go-toolchain=1 // upstream go cannot build this module: run go-toolchain
