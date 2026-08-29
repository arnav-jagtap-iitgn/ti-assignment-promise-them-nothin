# Multi-stage build: compile a static binary, ship it on a minimal base.
# Alpine (not scratch) is the runtime because the compose healthcheck shells
# out to wget.

FROM golang:1.22-alpine AS build
WORKDIR /src

# Dependencies first, so this layer caches independently of source changes.
# The only dependency is lib/pq, which has no transitive dependencies of its
# own — chosen partly for that reason.
# go.sum MUST be copied alongside go.mod. go.mod records which version is
# required; go.sum records the hash of that version's content, and Go refuses
# to compile a dependency it cannot verify. Omitting go.sum here produces a
# "missing go.sum entry" failure at the build step below -- confusing, because
# the file exists on the developer's machine and simply never entered the
# image.
COPY go.mod go.sum ./

# Fail here, with a clear message, if go.sum is incomplete -- rather than
# several layers later during compilation.
RUN go mod download && go mod verify

COPY *.go ./

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/service .

FROM alpine:3.20
RUN adduser -D -u 10001 relay
COPY --from=build /out/service /usr/local/bin/service
USER relay
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/service"]
