FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /loadsim .

FROM gcr.io/distroless/static-debian13:nonroot
COPY --from=build /loadsim /loadsim
ENTRYPOINT ["/loadsim"]
