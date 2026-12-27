FROM golang:1.24-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /modelfold .

FROM alpine:3.21
COPY --from=build /modelfold /usr/local/bin/modelfold
RUN mkdir /data && chown 1000:1000 /data
USER 1000:1000
ENV DB_PATH=/data/modelfold.db
VOLUME /data
EXPOSE 3215
HEALTHCHECK --start-period=60s CMD wget -q -O /dev/null http://127.0.0.1:3215/healthz
ENTRYPOINT ["modelfold"]
