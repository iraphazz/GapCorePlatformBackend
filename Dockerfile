# syntax=docker/dockerfile:1
FROM golang:1.27-alpine AS build
RUN apk add --no-cache git
WORKDIR /src
ENV GOPRIVATE=github.com/Gapcore/*
COPY go.mod go.sum ./
# The schema module is private: the token is mounted only for this step and
# never ends up in an image layer.
RUN --mount=type=secret,id=gh_token,env=GH_TOKEN \
    git config --global url."https://x-access-token:${GH_TOKEN}@github.com/".insteadOf "https://github.com/" && \
    go mod download && \
    git config --global --unset-all url."https://x-access-token:${GH_TOKEN}@github.com/".insteadOf
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/api ./cmd/api

# Distroless: no shell, no package manager, runs as non-root.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/api /api
EXPOSE 8080
USER nonroot:nonroot
ENTRYPOINT ["/api"]
