# self-reliant-gym-backend
self-reliant-gym-backend，support for that miniprogram

## 本地开发

Go 模块在 `apps/backend`，命令必须在那一层执行（仓库根目录没有 `go.mod`）：

```bash
# 1. 准备本机 MySQL：建库和账号（只需执行一次）
mysql -uroot -p -e "CREATE DATABASE IF NOT EXISTS gym DEFAULT CHARSET utf8mb4;
  CREATE USER IF NOT EXISTS 'gym'@'localhost' IDENTIFIED BY 'gymdev123';
  GRANT ALL PRIVILEGES ON gym.* TO 'gym'@'localhost'; FLUSH PRIVILEGES;"

# 2. 准备配置（.env 已被 .gitignore 忽略，从模板复制后填值）
cp .env.example .env

# 3. 启动 API，启动时自动加载 .env 并执行迁移，监听 18080
cd apps/backend && go run ./cmd/api
```

`.env` 中 `MYSQL_DSN` 默认指向 `127.0.0.1:3306`，按本机 MySQL 的账号口令改；`SESSION_SECRET` 至少 32 字节。国内网络下载依赖建议设置 `go env -w GOPROXY=https://goproxy.cn,direct`。

两份环境模板，别用错：

| 文件 | 用途 | 关键差异 |
|---|---|---|
| `.env.example` | 本机开发，`cp .env.example .env` | `GYM_LOCAL=1`、`WX_SECRET` 可空（登录退化为固定测试账号）、`MYSQL_DSN` 指 `127.0.0.1:3306` |
| `.env.production.example` | 服务器 | `GYM_LOCAL=0`、`WX_SECRET` 必填、口令全换真值 |

服务器上 `GYM_LOCAL=1` 且 `WX_SECRET` 为空时，所有登录都会落到同一个测试用户 `local_dev_user`，数据串成一片——这是最容易漏的一条。

切环境不用改文件，用 `ENV_FILE` 指定读哪一份，默认仍是向上查找 `.env`：

```bash
cd apps/backend
go run ./cmd/api                                  # 读 .env（开发）
ENV_FILE=../../.env.production go run ./cmd/api   # 只读这份，指错路径直接退出，不退回 .env
```

`.env`、`.env.production`、`.env.local` 都在 `.gitignore` 里，只提交两个 `*.example` 模板。

前端后台在 `apps/frontend`，`pnpm dev` 启动后由 Vite 把 `/api` 代理到 `127.0.0.1:18080`。

## 拍照识器材

小程序拍照后由后端调火山方舟的豆包视觉模型，返回器材名称与使用说明，并匹配动作库给出可用动作（暂不生成训练计划）。

- 接口：`GET /api/v1/gear/quota`、`POST /api/v1/gear/recognize`（multipart，字段 `image`，≤ 6MB）
- 历史：`GET /api/v1/gear/history`（本人最近 5 条）、`PUT /api/v1/gear/history/:id`（改名，不扣次数）
- 配置：`.env` 里填 `ARK_API_KEY`；不填时识别接口返回 503，其它功能不受影响
- 模型：`ARK_MODEL` 默认 `doubao-seed-2-0-mini-260428`，识别不准可换 `doubao-seed-2-1-lite-260915`
- 次数：非会员终身 3 次，会员每天 30 次；识别失败（含没认出器材）会退还次数
- 缓存：按图片 sha256 缓存 30 天，原图不落盘，只存结构化结果；每人另存最近 5 条历史，改名字只改展示名
- 动作：识别名去掉「坐姿/上斜」等修饰和「机/器」后缀后匹配 `exercises.equipment`，最多 5 条；库内动作可直接进详情，不足由模型补充并标「补充」；训练计划未接入
- 生产：nginx 只对 `/api/v1/gear/recognize` 放开 `client_max_body_size 8m`；微信后台还要登记 `uploadFile` 合法域名

## 容器部署

部署文件都集中在 `deploy/`：`Dockerfile`（多阶段，一次构建产出 `web` 和 `api` 两个镜像）、`docker-compose.yml`、`nginx.conf`（容器内）、`nginx.host.conf` + `nginx.limit.conf`（宿主机）。

**只有一份编排**，架构已经定死在里面：数据库在宿主机上（不在容器里），`web` 只把端口绑在 `127.0.0.1:18080`（宿主机 nginx 反代 + SSH 隧道调试），**不对外发布任何端口**。唯一保留的叠加文件是 `docker-compose.https.yml`，因为它依赖证书文件存在，没法并进基础文件。

构建上下文是**仓库根**（`Dockerfile` 里有 `COPY apps/backend/`、`COPY deploy/nginx.conf`），所以命令必须在仓库根目录执行。Compose 默认只读 compose 文件同级的 `.env`，因此要显式带上 `--env-file`：

```bash
docker compose --env-file .env -f deploy/docker-compose.yml up -d --build
docker compose --env-file .env -f deploy/docker-compose.yml logs -f api
docker compose --env-file .env -f deploy/docker-compose.yml down
```

访问 `http://127.0.0.1:18080`（或经宿主机 nginx 的 `https://gymadmin.voiddiver.cn`）：Nginx 托管后台静态页，并把 `/api/` 反向代理给 `api` 服务。

编排只有 `api` 和 `web` 两个服务。`api` 通过 `host.docker.internal` 连宿主机上的 MySQL——这个主机名由 `extra_hosts: host-gateway` 解析到 docker0 网关（`172.17.0.1`）。由此有两个前置条件：

- 宿主机 MySQL 的 `bind-address` 不能是 `127.0.0.1`（要 `0.0.0.0` 或 `172.17.0.1`）
- 业务账号的 host 不能是 `localhost`（要 `%` 或 `172.17.%`）

首次准备宿主机数据库（以 root 身份执行，Ubuntu 上 `sudo mysql` 免密进）：

```sql
CREATE DATABASE IF NOT EXISTS gym DEFAULT CHARSET utf8mb4;

-- 只需要这一个账号。host 用 % 是为了同时覆盖两种来源：
--   容器 → 172.17.0.1    Navicat SSH 隧道 → 127.0.0.1
CREATE USER IF NOT EXISTS 'gym'@'%' IDENTIFIED BY '<MYSQL_PASSWORD>';
GRANT ALL PRIVILEGES ON gym.* TO 'gym'@'%';
FLUSH PRIVILEGES;
```

`GRANT ALL ON gym.*` 已经包含 `SELECT / CREATE / DROP / SHOW VIEW / TRIGGER / EVENT`，备份和迁移都够用，不需要给 root。Ubuntu 自带的 `root@localhost` 是 `auth_socket` 认证，留给 `sudo mysql` 做手工维护即可，不要改它。

表结构由 `api` 启动时的迁移自动创建，不需要手工执行 SQL。

`.env` 里的 `MYSQL_DSN` **对容器和 `go run` 都生效**（compose 只是把它从环境变量透传给容器，不再覆盖）。所以两个环境的差别只在该变量的 host：

| 场景 | MYSQL_DSN 的 host |
|---|---|
| 本机 `go run`（`.env`） | `127.0.0.1` |
| 服务器容器（`.env.production`） | `host.docker.internal` |
| 将来换云数据库 | 实例域名 / 内网地址 |

`.env`、`.env.example`、`.dockerignore` 保持留在仓库根：前两个要同时被 compose 和 `go run` 读到（`config.LoadDotEnv` 只向上查找），最后一个必须作用于构建上下文根。

### 旧版：容器里跑 MySQL

早期编排把 `mysql:8.4` 放在容器里（named volume `gym-data`）。已经移除，原因是单机 1.7G 内存跑不动两套数据库，且宿主机本来就装了 MySQL。需要回看那份写法就用 git 历史：

```bash
git log --oneline -- deploy/docker-compose.yml
```

容器库和宿主机库是两套独立数据，切换前想清楚用哪套，别来回切。


## 本机构建，服务器只运行

服务器如果是 2C2G，在上面跑 `pnpm install` + `tsc` + `vite build` 会和 MySQL 抢内存直接把机器打死；而在 Apple Silicon 上直接 `docker build` 产出的是 arm64 镜像，传到 x86 服务器会 `exec format error`。用 `--platform linux/amd64` 走 QEMU 模拟编译又慢又容易崩。

所以构建拆成两步，全在本机原生完成：

```bash
./deploy/build.sh
```

脚本做三件事：

1. `pnpm exec tsc --noEmit && vite build` → `deploy/dist/web`（静态页与 CPU 架构无关）
2. `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build` → `deploy/dist/gym`（静态链接的 x86-64 二进制）
3. `deploy/Dockerfile.pack` 只做 `COPY`，打成 amd64 镜像并 `docker save` 成 `deploy/dist/gym-images.tar`（约 42MB）

`Dockerfile.pack` 里没有任何编译步骤，构建只需几秒，也不需要模拟。仓库根原有的 `deploy/Dockerfile` 保留，给有完整构建资源的机器（CI 等）用。

服务器侧：

```bash
scp deploy/dist/gym-images.tar user@<服务器>:/tmp/
ssh user@<服务器> 'docker load -i /tmp/gym-images.tar'
ssh user@<服务器> 'cd <仓库路径> && docker compose --env-file .env -f deploy/docker-compose.yml up -d'
```

镜像 tag 是 `self-reliant-gym-backend-api:latest` 和 `-web:latest`，与 compose 由 `name` + 服务名推导出的名字一致，`docker load` 后 compose 直接复用。**`up` 时不要带 `--build`**，否则会无视已加载的镜像重新构建。

### 一键发布

上面那堆命令可以交给脚本：

```bash
./deploy/publish.sh user@1.2.3.4              # 日常发布
./deploy/publish.sh user@1.2.3.4 --config     # 首次部署，连 compose 和 .env 一起传
./deploy/publish.sh user@1.2.3.4 --config --env .env.production   # 传生产配置
```

它按顺序做：连通性检查 → 调 `build.sh` 构建 → 建远程目录 → `scp` 上传镜像包 → `docker load` → `docker compose up -d`（不带 `--build`）→ 记一条版本记录 → 打印 `ps` 和内存占用。任何一步失败立即退出，不会留下半启动状态。

| 参数 | 作用 |
|---|---|
| `--path <dir>` | 服务器上的目录，默认 `/opt/gym`，必须是绝对路径 |
| `--config` | 同时上传 `deploy/docker-compose.yml`、配置文件和已备好的证书，首次部署用 |
| `--env <file>` | 配合 `--config` 指定上传哪份配置，默认 `.env`；生产部署用 `--env .env.production` |
| `--skip-build` | 跳过构建，直接发布已有的 `deploy/dist/gym-images.tar` |

三个刻意的设计：

- **默认不传 `.env`**。开发机上的 `.env` 通常是测试口令，直接覆盖服务器的生产密钥是会出事的，所以丢配置时脚本是报错退出、提示你加 `--config`，而不是悄悄传上去。
- **`--config` 上传前先校验**：`GYM_LOCAL=1`、`WX_SECRET` 为空、`SESSION_SECRET` 不足 32 字节、还留着 `__CHANGE_ME` 占位符，任何一条命中就直接退出并说明原因。这几项错了不会报错，只会静默地让所有人变成同一个测试用户，必须在传之前拦住。
- **不用 `rsync`**，只用 `scp` + `ssh`，服务器不需要额外装东西。

建议先配好免密钥登录（`ssh-copy-id user@host`），否则连通性检查、建目录、传包、load、up、ps 每一步都要输一次密码。

### 一键回滚

```bash
./deploy/rollback.sh user@1.2.3.4              # 回到上一版（先确认再执行）
./deploy/rollback.sh user@1.2.3.4 --list       # 先看发布历史，再决定回哪一版
./deploy/rollback.sh user@1.2.3.4 --to 202612011502
./deploy/rollback.sh user@1.2.3.4 --dry-run    # 只打印会做什么，不碰服务器
./deploy/rollback.sh user@1.2.3.4 --yes        # 线上已经挂了、不想再敲一次 y
```

`publish.sh` 每成功发一次就往服务器 `deploy/releases.log` 追加一行：时间、镜像包名、git 短版本、两个镜像 ID。回滚时脚本不假设「最后一行就是当前版本」，而是现场问 docker 线上跑的是哪两个 ID，拿它去记录里定位，再取前一条——所以**连续回滚两次会一路往更早走**，不会在同两版之间来回横跳。

| 参数 | 作用 |
|---|---|
| `--path <dir>` | 服务器上的目录，默认 `/opt/gym` |
| `--list` | 只列发布历史（新 → 旧），标出当前在跑的是哪一条 |
| `--to <版本>` | 回到指定版本，接时间戳（`202612011502`）或镜像包名 |
| `--yes` | 跳过确认 |
| `--dry-run` | 只打印计划 |

只回滚容器镜像，这四样故意不动：**数据库、compose、`.env`、证书**。数据库之所以能不动，是因为 `migrations/*.sql` 全是建表、加列，没有 `DROP`/`RENAME`/`TRUNCATE`，旧版本读新库照常跑，只是不认识新加的表和列；真要退数据只能用 `deploy/backup.sh` 的备份，那是另一件事。

三个刻意的设计：

- **镜像从哪来分三档**：服务器上还留着这套镜像（之前 load 过、只是 tag 被顶掉了）就只 `docker tag` 切回去，不传文件；否则用本机 `base/` 里的归档；再否则读服务器 `deploy/releases/`。前一种在「发版失败、反复回滚」时能省掉每次 42MB。
- **加载后校验镜像 ID**，和目标记录对不上就停住、不重启。带着错的镜像起来比现在这一版更糟。
- **全程不传 `.env`**，也不会帮你改 `.env`。改配置导致的问题回滚救不了，别指望它。

记录机制上线前发的版本没有 `releases.log`，这时脚本退化成按本机 `base/` 里最新的归档当当前版本，并在输出里明确说这是推测；线上镜像认不出是哪一版时它直接拒绝猜，要求用 `--list` + `--to` 指定。

### 后台访问方式（公网 8080 已关闭）

`web` 容器只绑 `127.0.0.1:18080`，后台只能经宿主机 nginx 的 https 域名访问：

```
https://gymadmin.voiddiver.cn
```

需要直连容器调试时走 SSH 隧道，不要重新开放公网端口：

```bash
ssh -L 18080:127.0.0.1:18080 user@host
# 浏览器打开 http://127.0.0.1:18080
```

后台页由 nginx 托管，`/api/` 反代给 `api`，前端 `fetch("/api/admin/v1...")` 是同源相对路径——不需要改前端代码，也不涉及 CORS。

> **历史入口已移除**：早期没有域名时 `web` 发布过 `0.0.0.0:8080`，用 `http://<公网IP>:8080` 打开后台。
> 它绕过 nginx 的 `/api/v1/` 收口，且登录口令与 session cookie 在公网明文传输，现已从编排里删除。
> 安全组里给 8080 的放行规则也应一并收掉，否则端口虽然没人监听，规则本身仍是暴露面。

`COOKIE_SECURE` 因此改为 `1`（见 `.env.production`）：全站只有 https，没有明文入口需要兼容。
若哪天又回到 `http://IP:端口` 访问，必须同时把它改回 `0`，否则浏览器会静默丢弃 Secure cookie，症状是登录返回成功、下一个接口却提示「请登录」。

### 对外 HTTPS（有域名之后）

小程序只接受 HTTPS + 已登记的合法域名，所以拿到域名后必须补一层证书。用叠加文件，不动基础编排：

```bash
# 1. 把 deploy/nginx.https.conf 里的 api.example.com 全部换成自己的域名
# 2. 放证书：deploy/certs/fullchain.pem（服务器证书 + 中间证书，顺序不能反）
#            deploy/certs/privkey.pem
# 3. 启动
docker compose --env-file .env -f deploy/docker-compose.yml -f deploy/docker-compose.https.yml up -d
# 4. 把 .env 里的 COOKIE_SECURE 改回 1，然后重启 api
```

叠加文件只做三件事：暴露 80/443、把 `nginx.https.conf` 挂进容器替换默认配置、挂载 `deploy/certs`（只读）。回滚就去掉 `-f deploy/docker-compose.https.yml` 重新 `up -d`。

走 `publish.sh` 的话不用手敲这些：

- 首次部署带 `--config`，脚本发现 `deploy/certs/fullchain.pem` 与 `privkey.pem` 都在，就把证书、叠加文件、`nginx.https.conf` 成套传上去（没证书就不传，避免 nginx 挂不上证书起不来）
- 之后日常 `publish.sh` 会检测服务器上有没有 `deploy/docker-compose.https.yml`，有就自动追加 `-f`，否则一次普通发布就会把 443 和证书挂载悄悄弄丢

`nginx.https.conf` 里 80 端口只做 301 跳转（保留 `/.well-known/acme-challenge/` 给 certbot 续期），443 上只开 TLS 1.2/1.3——小程序不接受更低版本。证书和 certbot webroot 目录都已写进 `.gitignore`，不进仓库。

证书来源：云厂商免费 DV 证书（下载 Nginx 格式直接拷）、`certbot certonly --webroot -w deploy/certbot/www -d api.example.com`、或挂在自己的 CDN/负载均衡上（此时不叠加那层 compose，改成回源 `18080:80` 并限制安全组）。

证书链不完整是小程序侧最常见的故障：`request:fail ssl hand shake error` 基本都是只传了服务器证书、漏了中间证书。

### 限流

两层，各管一段，互不替代：

| 层 | 位置 | 维度 | 挡什么 |
|---|---|---|---|
| nginx | `nginx.limit.conf` + `nginx.host.conf` | 客户端 IP | 单机换着接口刷、后台口令爆破 |
| API | `internal/handler/limit.go` | 用户 uid（JWT 里） | 一个真实账号拿到 token 后高频刷，换代理也绕不过 |

**为什么不加客户端签名**：小程序的包能被解包，签名密钥一定拿得到，它只能挡住手敲 Postman 的人，挡不住脚本。按 uid 的额度是服务端算的，脚本无法伪造。

nginx 侧三个 zone（都在 `nginx.limit.conf`，放 `/etc/nginx/conf.d/`）：

| zone | 用在 | 速率 |
|---|---|---|
| `gym_api` | `/api/v1/` | 30r/s，burst 60 |
| `gym_login` | `/api/v1/auth/wechat` | 120r/m，burst 60 |
| `gym_admin` | `/api/admin/v1/login` | 10r/m，burst 10 |

登录两个 zone 都比业务接口松/紧得有理由：`gym_login` 要容纳「健身房 WiFi 下几十人同时打开小程序」，`gym_admin` 只有一个运营在用，同时兼作口令爆破门槛。超限统一返回 `429` + `{"error":"操作太频繁，请稍后再试"}`，小程序会直接弹 toast。

API 侧是内存令牌桶，默认 5 令牌/秒、突发 30，可用环境变量调：

```bash
RATE_LIMIT_RPS=5      # 长期速率
RATE_LIMIT_BURST=30   # 瞬时并发上限
```

单机部署用内存即可（重启清零，几秒补满）；**扩到多实例必须换共享存储**，否则每个实例各算各的，实际放行速率是实例数的倍数。

`429` 不是 `401`，不会触发小程序的静默重登逻辑，页面只会看到一句「操作太频繁」。

### 动作库列表分页

`GET /api/v1/exercises` 返回的是**分页对象**，不是裸数组：

```json
{"Items":[{"ID":1,"Name":"坐姿推胸","Muscle":"胸","SubMuscle":"中胸",
           "Category":"器械","Equipment":"推胸机","ImageURL":"/assets/..."}],
 "Total":73,"PageNo":1,"PageSize":20}
```

两个约束：

- **`Items` 只有 7 个字段**，不含 `Guide` / `Setup` / `Mistakes`。教学文案动辄上百字，全量一起下发会到几百 KB，而所有列表页一个字段都用不到——详情页单独走 `GET /exercises/:id` 取全量。
- **分页参数是 `pageNo`（从 1 开始）+ `pageSize`，`pageSize` 不传默认 10，硬上限 200**。`parsePage` 会把 `pageSize=99999` 截到 200，`pageNo=0`、负数、非数字都退回第 1 页/默认值。

只有页号和页大小，没有 `offset`——偏移由服务端按 `(pageNo-1)*pageSize` 算，调用方不用关心。

客户端不用自己写循环：小程序 `api.ts` 的 `exercises()` 会按 `pageSize=200` 翻页拉齐后缓存在 `globalData`，一个会话只拉一次。这里显式用 200 而不是默认的 10，是因为五个页面都在本地筛选、需要全量：按 200 拉全量只要一两次请求，用默认的 10 要多一个数量级。

后台的 `/api/admin/v1/exercises` 使用**同一套分页口径**（`pageNo` / `pageSize`，默认 10），只是字段更全——编辑表单必须拿到 `Guide` / `Setup` / `Mistakes`。后台表格的筛选（部位、器材分类、关键词）也都走服务端，翻页和筛选会重新请求，不再一次性拉全量到浏览器。模板编辑器的「动作」下拉需要完整候选名，打开编辑器时按 `pageSize=200` 翻页拉齐一次。

### 图片 CDN（cdn.voiddiver.cn）

**它只服务静态图片，接口不经过它**——源站是 COS 对象存储，不是本机，`gymapi.voiddiver.cn` 仍然直接解析到源站 IP。

这条边界很重要：正因为接口没走 CDN，nginx 的 `$binary_remote_addr` 拿到的仍是真实客户端 IP，上面三个限流 zone 不需要 `real_ip` 还原。**哪天把接口挂到 CDN 前面，必须补 `set_real_ip_from` + `real_ip_header X-Forwarded-For`，否则所有用户会挤进同一个桶。**

接入图片 CDN 的三步（当前只完成了第一步的基础设施，COS 桶还是空的）：

1. 图片传到 COS，**路径必须与小程序包内结构一致**（`/assets/plans/xx.jpg`、`/assets/exercises/xx.gif`）——库里只存相对路径，由 `utils/image.js` 拼前缀，结构不一致会拼出 404。
2. 小程序 `config/env.js` 的 `CDN_IMG` 改成 `https://cdn.voiddiver.cn`，只改这一行，页面和数据库都不用动。
3. 微信后台「开发管理 → 开发设置」里登记该域名（官方文档没把 `<image>` 列为必须登记项，但正式版有被拦的反馈，免费加上更稳）。

两个坑：

- **不要开 Referer 防盗链**。小程序的 `<image>` 请求不带 Referer，一开全部 403，表现是「图片全白」。
- 缓存时间设长（图片内容不变），但**换图必须手动刷新**：文件名不变、缓存键不变，CDN 会继续返回旧图。

### 基础镜像拉不动时

Docker Hub 直连超时、加速器失效的情况下（`docker.mirrors.ustc.edu.cn`、`hub-mirror.c.163.com` 等已停服），先从可用代理取镜像再打回标准标签，`build.sh` 就能离线复用：

```bash
docker pull --platform linux/amd64 docker.1ms.run/library/alpine:3
docker tag docker.1ms.run/library/alpine:3 alpine:3
docker pull --platform linux/amd64 docker.1ms.run/library/nginx:alpine
docker tag docker.1ms.run/library/nginx:alpine nginx:alpine
```

只需要两个基础镜像：`alpine:3`（api 的底座）和 `nginx:alpine`（web 的底座）。数据库在宿主机上，不再需要拉 `mysql:8.4`。

## 内置数据与批量导入

动作库和官方模板不再写死在 Go 代码里，数据放仓库根的 `seed/`：

| 文件 | 内容 |
|---|---|
| `seed/exercises.json` | 73 条动作（部位、器械分类、要领、器械设置） |
| `seed/plans.json` | 2 个官方模板（`owner=0`、`published=true`），训练安排按动作名引用 |

`api` **启动时不读这些文件**，库里有什么就是什么。需要时通过后台的导入入口手动推一次（见下）。导入是幂等的：动作靠 `name` 唯一索引判重，模板靠显式 `ID`（11、12）判重，**只补不覆盖**——已存在的行原样保留，运营在后台改过的内容不会被冲掉。

> **新库/重装后必须手动导入一次**，否则动作库和模板都是空的，小程序里看不到任何内容。

镜像里也带了一份，位置 `/app/seed`，方便直接取出来用：

```bash
docker cp $(docker ps -qf name=api):/app/seed/exercises.json .
```

### 导入与导出

界面上，「训练资料」「训练模板」两页各有一组**导入 / 导出**按钮：

- **导入**：选 JSON 文件推送，弹窗里先显示能解析多少条
- **导出**：浏览器直接下载 `exercises-20261118.json` / `plans-20261118.json`，结构和 `seed/*.json` 一致，可以原样拿去另一个环境导入

接口层面，都需要管理员账号：

| 方法 | 路径 | 说明 |
|---|---|---|
| POST | `/api/admin/v1/import/exercises` | 导入动作 |
| POST | `/api/admin/v1/import/plans` | 导入模板 |
| GET | `/api/admin/v1/export/exercises` | 导出全部动作（按 ID 升序） |
| GET | `/api/admin/v1/export/plans` | 导出官方模板（`owner=0`）；加 `?all=1` 连用户计划一起导 |

导入的请求体两种写法都接受：

```bash
curl -X POST http://127.0.0.1:18080/api/admin/v1/import/exercises \
  -H 'Content-Type: application/json' -H 'X-Gym-Admin: 1' \
  --cookie 'gym_admin=...' \
  -d @seed/exercises.json            # 裸数组，也可以是 {"items":[...]}
```

响应是 `{"created":n,"skipped":n,"total":n}`。

两条注意：

- **模板不带 `ID` 时每次都新建一条**，重复导入同一份文件会产生多份。要幂等就在 JSON 里写上 `ID`
- 导入的动作/模板不会覆盖已有记录，内容要改走后台编辑

跨环境搬运营数据的完整流程：源环境「导出」→ 目标环境「导入」。**先动作后模板**，因为模板按动作名引用。

### 图片地址

`ImageURL`（动作示范图）和模板的 `Meta.Cover`（封面）在库里只存**相对路径**，形如 `/assets/exercises/bench-press.png`，域名不写进数据，由前端统一拼前缀：

| 位置 | 常量 | 拼法 |
|---|---|---|
| 后台前端 | `apps/frontend/src/config.ts` 的 `CDN_IMG` | `imgUrl()`，列表缩略图、表单预览都用它 |
| 小程序 | `self-reliant-gym/config/env.js` 的 `CDN_IMG` | `utils/image.js` 的 `img()` |

**两处都必须填**，当前都是 `https://cdn.voiddiver.cn`。只填小程序那边的话，小程序正常、后台预览全是裂图——后台静态目录里没有 `/assets/exercises` 这些图，相对路径在后台一定会 404。

导入的 JSON 里也按相对路径写。老数据里填过的 `https://` 完整链接继续可用（拼前缀时会原样返回），后端只拦 `http://`——正式版真机上 `<image>` 会被微信拦截。

## 1.7G 机器的内存调优

`deploy/docker-compose.yml` 已按 1.7G 内存（2G 规格）配好容器预算：

| 服务 | mem_limit | 实测常驻 |
|---|---|---|
| api | 128m | 约 30MB |
| web | 64m | 约 12MB |

宿主机系统 + dockerd 约 350MB，容器合计 192MB，剩下的留给**宿主 MySQL** 和文件缓存。数据库不在容器里，它的内存要靠 `/etc/mysql/mysql.conf.d/mysqld.cnf` 的 `[mysqld]` 段控制：

```ini
bind-address = 0.0.0.0
performance_schema = OFF
innodb_buffer_pool_size = 128M
max_connections = 50
skip-name-resolve
```

- `performance_schema = OFF`：省内存的大头。默认开启时持续采集一万多个指标，常驻会从约 450MB 降到 200MB 以下。本项目没有依赖它做监控。
- `innodb_buffer_pool_size = 128M`：8.0 和 8.4 默认都是 128M，显式写出来防止未来版本改默认值时被悄悄放大。
- `max_connections = 50`：默认 151，每个连接都占线程栈和缓冲区，这个业务的量级用不到。
- `skip-name-resolve`：只按 IP 匹配，跳过反向 DNS。
- `bind-address`：容器从 `172.17.0.1` 过来，写 `127.0.0.1` 会连不上。放开后**务必确认安全组没对公网放行 3306**。

### swap 与内核参数

首次部署时在服务器上跑一次（幂等，可重复执行）：

```bash
sudo ./deploy/server-init.sh
```

它会创建 2GB swapfile 并写入 `/etc/fstab`（已有 swap 则跳过），同时把 `vm.swappiness` 调到 10。默认值 60 会在内存还宽裕时就把 MySQL 的 buffer pool 换出到磁盘，查询延迟会从毫秒级跳到几十毫秒；10 表示只在真的吃紧时才用 swap，把它当兜底而不是日常资源。

起完服务后用 `docker stats --no-stream` 看容器占用，再用 `systemctl status mysql` 或 `mysqladmin status` 看宿主 MySQL 的常驻。两边加起来逼近物理内存，就该考虑把数据库拆到独立实例了。

## 备份与恢复

数据在宿主机 MySQL 里，`docker compose down`、重新发布、重启容器都不影响它。但这**不等于备份**：误删数据、迁移脚本写错、业务逻辑把数据刷坏、磁盘故障，这几种情况都没有退路。所以需要定时导出一份逻辑备份。

```bash
./deploy/backup.sh                  # 备份一次，保留 7 天
./deploy/backup.sh --keep 14        # 保留 14 天；--keep 0 表示永不清理
./deploy/backup.sh --out /data/bak  # 换个输出目录，比如挂载的数据盘
./deploy/backup.sh --install-cron   # 写进 root crontab，每天 03:30 自动跑（已存在则跳过）
```

产物是 `backups/gym_<时间戳>.sql.gz`，用宿主机的 `mysqldump --single-transaction --quick` 连 `127.0.0.1:3306` 导出：走 InnoDB 一致性快照不锁表，逐行发送不占内存。生成时先写 `.tmp`、校验通过才 `mv` 成正式文件名，被 OOM Killer 杀掉也不会留下一个看起来正常、实际截断的包。

校验有两条：`gzip -t` 过压缩完整性，再检查结尾有没有 `-- Dump completed`。只查前者不够——截断的 gzip 流未必报错。

前提是宿主机装了 `mysqldump`（`mysql-server` / `mysql-client` 都带），且 `.env` 里的 `MYSQL_PASSWORD` 与 `gym` 账号口令一致。脚本用 `gym` 连接，不需要 root：`GRANT ALL ON gym.*` 已覆盖备份所需的全部权限，本项目的迁移只建表、没有存储过程，所以不传 `--routines`。

恢复（dump 里带 `CREATE DATABASE` 和 `DROP TABLE IF EXISTS`，会覆盖同名库的表）：

```bash
gunzip -c backups/gym_20261113_033000.sql.gz | mysql -h127.0.0.1 -uroot -p
```

恢复前先 `cp` 一份现在的库，或者拿一个临时库名试一遍——`DROP TABLE IF EXISTS` 是直接生效的，没有二次确认。

**备份和数据库在同一块盘上，盘坏了会一起没。** 定期把 `backups/` 里最新的那份 `scp` 回本地，或者传对象存储，才算完整。

清理只匹配 `gym_*.sql.gz`，`backups/` 里手工导出的 `.sql`（项目里那几份 `plans_*.sql`）不会被删。
