# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal

ENV CGO_ENABLED=0
RUN go build -trimpath -ldflags="-s -w" -o /out/jobsniper ./cmd/jobsniper
RUN mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot

WORKDIR /app
COPY --from=build /out/jobsniper /app/jobsniper
COPY --from=build --chown=nonroot:nonroot /out/data /app/data

VOLUME ["/app/data"]

ENTRYPOINT ["/app/jobsniper"]
