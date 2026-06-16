FROM golang:1.22-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY main.go ./
RUN CGO_ENABLED=0 GOOS=linux go build -ldflags "-s -w" -o /out/relay ./...

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/relay /relay
EXPOSE 8080
# Numeric so Kubernetes' runAsNonRoot admission check can verify (it cannot
# resolve named users from a scratch-ish image). `nonroot` in distroless is 65532.
USER 65532:65532
ENTRYPOINT ["/relay"]
