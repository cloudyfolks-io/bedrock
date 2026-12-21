# Distribution bearer token compatibility

Run the opt-in check from this directory with `go test -count=1 ./...`.
It exercises Bedrock-issued tokens against Distribution v3.1.2's access
controller and a JWKS containing only the test public key. It uses no listener
or storage backend. The separate module keeps Distribution out of Bedrock's
runtime dependencies.
