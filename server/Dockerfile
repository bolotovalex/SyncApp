FROM golang:1.26-alpine AS build
WORKDIR /src
ENV CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY *.go dashboard.html ./
COPY web ./web
RUN test -z "$(gofmt -l *.go)" \
    && go vet -mod=readonly ./... \
    && go test -mod=readonly -v ./... \
    && go build -mod=readonly -trimpath -o /out/personal-drive-server . \
    && mkdir -m 0700 /system /data

FROM scratch
USER 65532:65532
COPY --from=build /out/personal-drive-server /personal-drive-server
COPY --from=build --chown=65532:65532 /system /system
COPY --from=build --chown=65532:65532 /data /data
ENTRYPOINT ["/personal-drive-server"]
