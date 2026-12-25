FROM golang:1.27 AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -o /failure .

FROM scratch
USER 65532:65532
COPY --from=builder /failure /failure
ENTRYPOINT ["/failure"]
