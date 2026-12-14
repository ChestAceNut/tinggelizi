# 听个栗子 · GEMINI NUT

音乐播放器，音源对接洛雪（lxserver），支持本机播放与小爱音箱。

## 功能

- 在线搜索歌曲 / 歌手 / 专辑，排行榜
- 本机 / 小爱音箱切换，播放队列、收藏、歌词
- 洛雪账号登录，音箱绑定与共享
- 小爱语音点歌接管
- 响应式界面（桌面 / 平板 / 手机）

## 快速开始

需要先运行 [lxserver](https://github.com/XCQ0607/lxserver)（默认端口 9527）。

```bash
git clone https://github.com/ChestAceNut/tinggelizi.git
cd tinggelizi
go run .
```

打开 <http://127.0.0.1:9528/>，按页面提示配置洛雪地址并登录。

## Docker

```yaml
services:
  tinggelizi:
    image: ghcr.io/chestacenut/tinggelizi:latest
    container_name: tinggelizi
    restart: unless-stopped
    network_mode: host
    environment:
      TZ: Asia/Shanghai
      DATA_DIR: /data
    volumes:
      - ./data:/data
```

```bash
docker compose up -d
```

镜像 `ghcr.io/chestacenut/tinggelizi:latest`（amd64 / arm64），自动拉取，无需本地构建。打开 `http://宿主机IP:9528/`。

## 配置

| 环境变量 | 说明 |
| --- | --- |
| `LX_ADDRESS` | lxserver 地址（可选，默认走首次配置页） |
| `LX_ADMIN_PASSWORD` | lxserver 管理员密码（可选） |
| `STREAM_HOST` | 音箱拉流 IP（可选，自动识别不对时才填） |
| `BIND_ADDR` | 网页监听地址（默认 `127.0.0.1`） |
| `DATA_DIR` | 数据目录（Docker 默认 `/data`） |


## License

[MIT](LICENSE)

## 免责声明

本项目仅供个人学习交流，不提供任何音乐内容。歌曲、歌词、封面等数据来自用户自行对接的 lxserver 及其音源，版权归原平台及权利方所有，请支持正版。

使用本项目产生的账号、版权及法律风险由使用者自行承担。禁止将本项目用于商业或违法用途。

## 致谢

音源对接 [XCQ0607/lxserver](https://github.com/XCQ0607/lxserver)，感谢该项目。
