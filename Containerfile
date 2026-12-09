FROM --platform=$BUILDPLATFORM node:24-bookworm-slim@sha256:f3690d9da7fcdea20facb2f14f08cbd0f6e442164d8b4bae44f11e850597b48f AS ui
WORKDIR /src/ui
RUN corepack enable
COPY ui/ ./
RUN pnpm install --frozen-lockfile
RUN pnpm --filter login build
RUN pnpm --filter panel build

FROM --platform=$BUILDPLATFORM golang:1.27@sha256:a9a48511c94092783cd3f8021dc1588e1a8c38c7a1a1365dc14014785c9da7bc AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=ui /src/internal/authn/server/ui/dist /src/internal/authn/server/ui/dist
COPY --from=ui /src/internal/proxy/ui/dist /src/internal/proxy/ui/dist
RUN chmod -R a+rX dist/release
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags "-X github.com/cloudyfolks-io/bedrock/internal/cli.Version=${VERSION}" -o /bedrock ./cmd/bedrock

FROM gcr.io/distroless/static:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build --chmod=0755 /bedrock /bedrock
COPY --from=build /src/dist/release /release
ENTRYPOINT ["/bedrock"]
