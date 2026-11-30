# raidmon —— 采集/展示容器
# 说明：需要访问阵列卡的 megaraid 字符设备，运行参数见 docker-compose.yml
FROM alpine:3.21 AS build
RUN apk add --no-cache go
WORKDIR /src
COPY go.mod ./
COPY *.go ./
COPY web ./web
ARG VERSION=1.0.8
RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.Version=${VERSION}" -o /out/raidmon .

FROM alpine:3.21
RUN apk add --no-cache smartmontools tzdata ca-certificates && \
    cp /usr/share/zoneinfo/Asia/Shanghai /etc/localtime
WORKDIR /app
COPY --from=build /out/raidmon /app/raidmon
COPY bin/linux-amd64/storcli64 /app/storcli64
COPY entry.sh /app/entry.sh
ENV TZ=Asia/Shanghai
EXPOSE 8899
ENTRYPOINT ["/app/entry.sh"]
CMD ["-listen", ":8899", "-storcli", "/app/storcli64"]
