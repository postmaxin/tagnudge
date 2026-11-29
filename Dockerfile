# syntax=docker/dockerfile:1
FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/tagnudge ./cmd/tagnudge

FROM build AS test
RUN test -z "$(gofmt -l .)" && go vet ./... && go test ./...

FROM gcr.io/distroless/static-debian12:nonroot AS final
COPY --from=build /out/tagnudge /tagnudge
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["/tagnudge"]
