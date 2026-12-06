FROM golang:1.26-alpine AS build
WORKDIR /src
COPY go.mod go.sum main.go sqlite*_test.go ./
RUN CGO_ENABLED=0 go test -mod=readonly -v -count=1 ./...
RUN CGO_ENABLED=0 go build -trimpath -o /probe .

FROM scratch
USER 65532:65532
COPY --from=build /probe /probe
ENTRYPOINT ["/probe"]
