module github.com/cloudyfolks-io/bedrock/hack/registry-token-compat

go 1.27

require (
	github.com/cloudyfolks-io/bedrock v0.0.0
	github.com/distribution/distribution/v3 v3.1.2
	github.com/go-jose/go-jose/v4 v4.1.6
)

require (
	github.com/sirupsen/logrus v1.10.2 // indirect
	golang.org/x/sys v0.48.0 // indirect
)

replace github.com/cloudyfolks-io/bedrock => ../..
