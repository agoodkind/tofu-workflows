FROM docker.io/library/golang:1.27.5@sha256:6db9523eb7ed8157357b9730693b4f860d7b087b22b3beda68c31f222a90f3c4 AS build
ENV GOOS=linux GOARCH=amd64 CGO_ENABLED=0
WORKDIR /src
COPY . .
RUN make build

FROM docker.io/library/debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=ghcr.io/opentofu/opentofu:1.13.11@sha256:5223c0208298aa2af371ed072cb2401b60823c5508e56060d0b89d60c19a691f /usr/local/bin/tofu /usr/local/bin/tofu
ADD --checksum=sha256:55a73f40dfac9bee4a3bde83d8e8ff9364ba35816c4921adca949dc4fb9ba3ef --chmod=0755 https://github.com/cloudflare/cloudflared/releases/download/2026.12.0/cloudflared-linux-amd64 /usr/local/bin/cloudflared
COPY --from=build /src/dist/tofu-workflows /usr/local/bin/tofu-workflows
ENTRYPOINT ["/usr/local/bin/tofu-workflows"]
