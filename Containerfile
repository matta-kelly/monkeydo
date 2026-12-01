# monkeydo's release: the binary built with its version, which crate publishes as an OCI artifact (crate.toml
# [[artifacts]]). crate builds it from the commit's tree with VERSION, the version it tags, and the files of the last
# stage are the artifact: monkeydo/bin/monkeydo and monkeydo/VERSION, as a node's bootstrap installs them (dazoo,
# nodes/mutable/_sync/apply.sh). monkeydo has no modules beyond the standard library, and GOTOOLCHAIN=local keeps Go
# from fetching another toolchain, so the build reaches no network. The build fails when the binary does not say the
# version it was built with.
FROM docker.io/library/golang:1.27-trixie@sha256:430985542100b871e108ccc00e8dcc5eef08ca14ee5825e98ebf563d8ffec4ee AS build
ARG VERSION
ENV CGO_ENABLED=0 GOTOOLCHAIN=local
WORKDIR /src
COPY . .
RUN test -n "$VERSION" \
 && go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/monkeydo/bin/monkeydo ./cmd/monkeydo \
 && printf '%s\n' "$VERSION" >/out/monkeydo/VERSION \
 && test "$(/out/monkeydo/bin/monkeydo version)" = "$VERSION"

FROM scratch
COPY --from=build /out/ /
