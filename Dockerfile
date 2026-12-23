# 先运行 ./build.sh，或者把下载的 agy-meter-server 放进 dist/，再：
#   docker build -t agy-meter-server .
#   docker run -d --name agy-meter -p 127.0.0.1:8787:8787 -v agy-meter:/data agy-meter-server
#   docker logs agy-meter      # 查看创建管理员的链接
FROM alpine:3 AS base
RUN apk add --no-cache ca-certificates && mkdir /data && chown 65532:65532 /data

FROM scratch
COPY --from=base /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=base --chown=65532:65532 /data /data
COPY dist/agy-meter-server /agy-meter-server
USER 65532:65532
# 容器内必须监听所有地址，对外只通过 docker run -p 127.0.0.1:... 暴露。
# 反向代理的请求来自容器网关，所以信任私有网段传来的 X-Forwarded-*。
ENV AGY_METER_LISTEN=0.0.0.0:8787 AGY_METER_DATA=/data AGY_METER_TRUSTED_PROXIES=127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16
VOLUME /data
EXPOSE 8787
ENTRYPOINT ["/agy-meter-server"]
