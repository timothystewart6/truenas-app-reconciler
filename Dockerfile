# Multi-stage build of the minimal one-shot reconciler container.
# The final image is scratch plus CA certificates and one static binary,
# runs as an unprivileged non-root user, and has no shell or package manager.
FROM golang:1.26.12 AS build

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal

# Static binary: no libc dependency, so the runtime image needs nothing else.
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' \
    -o /truenas-app-reconciler ./cmd/truenas-app-reconciler

# Runner-local lock directory for -lock-dir. Created in the build stage so
# the scratch image can ship it owned by the non-root user; when a fresh
# named volume is mounted at /run/locks, Docker initializes the volume from
# this directory's ownership, so non-root lock writes work out of the box.
RUN mkdir -p /locks && chown 65532:65532 /locks

FROM scratch
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /truenas-app-reconciler /truenas-app-reconciler
COPY --from=build --chown=65532:65532 /locks /run/locks

# Unprivileged numeric user; the helper needs no port, no home, and no shell.
USER 65532:65532
ENTRYPOINT ["/truenas-app-reconciler"]
