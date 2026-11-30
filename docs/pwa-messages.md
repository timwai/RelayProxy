# PWA 一期：消息

默认关闭。启用 Server YAML：

```yaml
pwa:
  enabled: true
```

重启 Server，通过可信 HTTPS 中继端口访问 /pwa/，使用身份 ID 和设备名申请审批，批准 pwa.messages 后将设备加入现有消息渠道目标。iOS 添加到主屏幕后在应用内开启通知。无需新端口、数据库或 Node.js 运行环境。

PWA 只申请消息能力，不具有代理、出口或管理权限。使用独立 P-256 签名密钥与单次挑战，Cookie 会话每次请求检查审批与身份状态。消息历史仅查询分发给当前设备的记录，最多 500 条。已读及清除状态按设备独立存储，不删除 Server 或其他设备的消息。前台 5 秒刷新，后台停止轮询。系统通知仅含通用提示，消息和验证码不进入 Web Push payload 或 Service Worker 缓存。VAPID 私钥与订阅持久化在现有数据库。推送服务商接受仅标记 queued，不代表客户端已读或送达。Server 须可访问浏览器推送服务商。

一期暂不包含附件、文件、RDP、SSH、P2P、真正的后台传输。PWA 消息沿用现有 Server 可见的消息存储语义，不是端到端加密。

验收：未审批、撤销、跨身份、非目标设备消息隔离；现有渠道与 Agent 投递兼容；真实 iOS/Android Web Push；重启后 VAPID 保持不变；离线重新打开后查看历史。配置开关需重启。

从源码直接构建时，应先在 server/web/frontend 执行 npm install 与 npm run build，以更新管理后台中的 PWA 审批卡片；正常 Server 打包流程应包含前端构建。关闭配置开关需要重启 Server。推送状态 queued 代表浏览器推送服务接收，不代表已送达。
