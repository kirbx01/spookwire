FROM golang:1.23-alpine AS build
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/spookwire ./cmd/spookwire

FROM alpine:3.20
RUN addgroup -S spookwire \
	&& adduser -S -G spookwire -h /data spookwire \
	&& mkdir -p /data \
	&& chown spookwire:spookwire /data
COPY --from=build /out/spookwire /usr/local/bin/spookwire
USER spookwire
WORKDIR /data
ENV SPOOKWIRE_DB=/data/spookwire.db \
	SPOOKWIRE_LISTEN=:8080 \
	SPOOKWIRE_ADMIN=:9090
VOLUME /data
EXPOSE 8080 9090
HEALTHCHECK --interval=10s --timeout=3s --start-period=5s --retries=3 \
	CMD wget -q -O /dev/null http://127.0.0.1:9090/healthz || exit 1
ENTRYPOINT ["spookwire"]
CMD ["serve"]
