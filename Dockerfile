FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY web/ ./web/
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/tinio .

FROM busybox:1.36.1
COPY --from=build --chown=65534:65534 /out/tinio /tinio
RUN mkdir -p /data && chown 65534:65534 /data
USER 65534:65534
EXPOSE 9000
VOLUME ["/data"]
ENTRYPOINT ["/tinio"]
