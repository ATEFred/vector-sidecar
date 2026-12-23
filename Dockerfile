# syntax=docker/dockerfile:1.6
FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/sidecar .

FROM alpine:3.20
RUN adduser -D -H -u 10001 app
COPY --from=build /out/sidecar /usr/local/bin/sidecar
ENV LISTEN=":8081"
EXPOSE 8081
USER app
ENTRYPOINT ["/usr/local/bin/sidecar"]
