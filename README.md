# 听个栗子 · GEMINI NUT

基于洛雪（lxserver）音源的音乐播放器，支持本机播放与小爱音箱。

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

```bash
# 先把 docker-compose.yml 里的 STREAM_HOST 改为宿主机局域网 IP
docker compose up -d --build
```

打开 `http://宿主机IP:9528/`。端口：`9528` 网页，`9529` 音箱拉流。

## 配置

| 环境变量 | 说明 |
| --- | --- |
| `LX_ADDRESS` | lxserver 地址（可选，默认走首次配置页） |
| `LX_ADMIN_PASSWORD` | lxserver 管理员密码（可选） |
| `STREAM_HOST` | 音箱拉流的局域网 IP（Docker 必填） |
| `BIND_ADDR` | 网页监听地址（默认 `127.0.0.1`） |
| `DATA_DIR` | 数据目录（Docker 默认 `/data`） |

仅供局域网使用，不要映射到公网。

## License

暂无。
