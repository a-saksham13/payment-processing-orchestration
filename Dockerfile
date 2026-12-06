FROM golang:1.25-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG BUILD_TAGS=postgres
RUN CGO_ENABLED=0 go build -tags="${BUILD_TAGS}" -trimpath -ldflags="-s -w" -o /out/payrail ./cmd/payrail

FROM alpine:3.20
RUN addgroup -S payrail && adduser -S -G payrail payrail
COPY --from=build /out/payrail /usr/local/bin/payrail
USER payrail
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/payrail"]
