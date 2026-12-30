# syntax=docker/dockerfile:1
# Cross-compiled, so that a multi-arch build needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.26.12 AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /out/tagnudge ./cmd/tagnudge

FROM build AS test
RUN test -z "$(gofmt -l .)" && go vet ./... && go test ./...

FROM gcr.io/distroless/static-debian12:nonroot AS final
COPY --from=build /out/tagnudge /tagnudge
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/tagnudge"]
