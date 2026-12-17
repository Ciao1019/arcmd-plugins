FROM --platform=$BUILDPLATFORM golang:1.27.3-alpine AS build
WORKDIR /src
COPY go.mod *.go ./
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=linux GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /bin/arcsync-linux-${TARGETARCH} .

FROM scratch
ARG TARGETARCH
COPY --from=build --chmod=0555 /bin/arcsync-linux-${TARGETARCH} /arcsync
ENV ARCSYNC_ADDR=:8080 ARCSYNC_DATA=/data
EXPOSE 8080
ENTRYPOINT ["/arcsync"]
