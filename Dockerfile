# syntax=docker/dockerfile:1.7@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e

FROM golang:1.25.10-alpine3.22@sha256:26b4d7113039cd51356bd7930ecafd1031d2975dc3b6940ec8ed09457e17cf95 AS build

WORKDIR /src
COPY go.mod go.sum ./
COPY vendor ./vendor
COPY cmd ./cmd
COPY internal ./internal

ARG VERSION=dev
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
	go build -mod=vendor -buildvcs=false -trimpath \
    -tags netgo,osusergo \
    -ldflags="-s -w -buildid= -X main.version=${VERSION}" \
    -o /out/teleboyankeeper ./cmd/teleboyankeeper

FROM gcr.io/distroless/static-debian12:nonroot@sha256:aef9602f8710ec12bde19d593fed1f76c708531bb7aba205110f1029786ead7b

WORKDIR /app
COPY --from=build /out/teleboyankeeper /app/teleboyankeeper

USER nonroot:nonroot
ENTRYPOINT ["/app/teleboyankeeper"]
