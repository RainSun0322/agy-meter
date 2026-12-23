# 先运行 ./build.sh，或者把下载的 agy-meter-server 放进 dist/，再：
#   docker build -t agy-meter-server .
#   docker run -d --name agy-meter -p 127.0.0.1:8787:8787 -v agy-meter:/data agy-meter-server
#   docker logs agy-meter      # 查看创建管理员的链接
# 升级时重新构建，执行 docker rm -f agy-meter，再用同样的 docker run 启动。数据在 agy-meter 卷里。
FROM alpine:3 AS base
RUN apk add --no-cache ca-certificates && mkdir /data && chown 65532:65532 /data
# scratch 里什么都没有，所以先在 /image 里准备好。临时目录供 SQLite 排序较多数据时使用；
# 直接复制 /tmp 会丢掉 1777 权限，非 root 用户就写不进去，连同上级目录一起复制则不会。
COPY dist/agy-meter-server /image/
RUN chmod 755 /image/agy-meter-server && mkdir -m 1777 /image/tmp

FROM scratch
COPY --from=base /image/ /
COPY --from=base /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/
COPY --from=base --chown=65532:65532 /data /data
USER 65532:65532
# 容器内必须监听所有地址，对外只通过 docker run -p 127.0.0.1:... 暴露。
# 反向代理的请求来自容器网关，所以信任私有网段传来的 X-Forwarded-*。
ENV TMPDIR=/tmp AGY_METER_LISTEN=0.0.0.0:8787 AGY_METER_DATA=/data AGY_METER_TRUSTED_PROXIES=127.0.0.0/8,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16
VOLUME /data
EXPOSE 8787
ENTRYPOINT ["/agy-meter-server"]
