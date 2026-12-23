FROM golang:1.22-alpine AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags "-s -w" -o /out/agentnet ./cmd/agentnet

FROM alpine:3.20
RUN apk add --no-cache ca-certificates
COPY --from=build /out/agentnet /usr/local/bin/agentnet
COPY LICENSE /usr/local/share/doc/agentnet/LICENSE
ENTRYPOINT ["agentnet"]
CMD ["version"]
