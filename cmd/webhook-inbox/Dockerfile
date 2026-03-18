# The build context is this directory only, so no key can reach the image. The
# command uses the standard library alone and needs no go.mod.
FROM golang:1.27.5-alpine AS build
WORKDIR /src
COPY main.go .
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /webhook-inbox main.go && mkdir /data

FROM scratch
COPY --from=build /webhook-inbox /webhook-inbox
# A new volume takes its owner from this directory.
COPY --from=build --chown=65532:65532 /data /data
USER 65532:65532
ENTRYPOINT ["/webhook-inbox"]
