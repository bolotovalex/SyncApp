FROM golang:1.26-alpine AS build
WORKDIR /src
ENV GOOS=windows GOARCH=amd64 CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go mod download
COPY pipe_windows.go pipe_windows_test.go ./
RUN go vet -mod=readonly ./... \
    && mkdir /out \
    && go test -mod=readonly -c -o /out/ipc.test.exe

FROM scratch
COPY --from=build /out/ /
