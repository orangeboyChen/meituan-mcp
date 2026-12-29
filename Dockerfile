FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY app.go app.html logging.go main.go tools.go database.go session.go orders.go exit_linux.go ./
RUN CGO_ENABLED=0 go build -trimpath -o /gateway .
FROM scratch
COPY --from=build /gateway /gateway
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/gateway"]
