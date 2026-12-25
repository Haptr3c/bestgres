# The compiler runs on the platform of the builder and cross-compiles, so no emulation is needed
FROM --platform=${BUILDPLATFORM} golang:1.27 AS builder

WORKDIR /app
# Copy the go.mod and go.sum files
COPY go.mod go.sum ./
# Download the go module dependencies
RUN go mod download

# Copy the entire project directory
COPY . .

ARG TARGETARCH
ARG TARGETOS
# Build
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o operator ./cmd

# Use a minimal image
FROM scratch

# Unprivileged user. Init containers override it with the user of the database image.
USER 65532:65532

# Copy the manager binary
COPY --from=builder /app/operator /operator

# Run the manager binary
ENTRYPOINT ["/operator"]
