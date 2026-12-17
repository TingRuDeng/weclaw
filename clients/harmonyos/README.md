# WeClaw HarmonyOS 原生轻壳

本目录是 WeClaw 移动端的 HarmonyOS 7.0（API 26.0.0）原生轻壳。轻壳只负责承载 Web PWA、设备令牌保管、主机切换、扫码配对与网络离线引导，业务页面仍由 `mobile/static/` 提供。

## 环境

- DevEco Studio，内置 HarmonyOS SDK `26.0.1`（API 26）
- hvigor `6.26.22`
- JDK 使用 DevEco Studio 自带 JBR

## 构建

```bash
cd clients/harmonyos
cp build-profile.example.json5 build-profile.json5
# JAVA_HOME、DEVECO_SDK_HOME 与 PATH 指向本机 DevEco Studio 自带的 JBR、SDK、Node、ohpm 与 hvigor。
hvigorw assembleHap --mode module -p module=entry@default -p product=default -p buildMode=debug --no-daemon
```

`hvigorw` 默认把缓存写入用户主目录的 `.hvigor`；在受限环境中用 `HVIGOR_USER_HOME` 指定可写目录。

产物路径：`entry/build/default/outputs/default/entry-default-unsigned.hap`；启用自动签名后同时生成 `entry-default-signed.hap`。

## 签名

`products[0]`（`"name": "default"`）固定包含 `"signingConfig": "default"`。开启 DevEco Studio 自动签名后，IDE 会在被忽略的 `.sign/sign-config.json5` 中写入同名签名方案，构建产物为 `entry-default-signed.hap`，可直接安装到真机。

`.sign/sign-config.json5` 未生成或 `signingConfigs` 为空时，hvigor 跳过签名并只产出 `entry-default-unsigned.hap`，退出码仍为 0；此时保留 `"signingConfig": "default"` 不会阻断构建。未签名包缺少签名文件，真机安装会报 `code:9568320 error: no signature file`。

`compileSdkVersion` 固定为 `26.0.1`，与本机 DevEco Studio 内置 SDK 版本一致；`compatibleSdkVersion` 与 `targetSdkVersion` 为 `26.0.0`。编译器的版本校验要求 `compileSdkVersion` 精确匹配已安装 SDK，写成 `26.0.0` 会被拒绝。

`build-profile.json5` 由本地从示例复制，已被 Git 忽略；签名材料同样不进入 Git。

## 使用

1. 在手机与 WeClaw 服务之间建立可达网络，例如 MeshArc 或 Tailscale。
2. 启动轻壳，扫描 `weclaw mobile pair` 生成的二维码，或手动输入服务地址 `http://10.0.0.10:18012` 这类占位示例。
3. 使用 `http://` 地址时，轻壳在扫码、手动添加、切换或重试加载前提示一次明文风险；同一次操作只提示一次。
4. 打开网页后由 WeClaw PWA 完成配对；设备令牌只保存在系统 Asset Store。

## 安全边界

- 仅申请 `ohos.permission.INTERNET` 与 `ohos.permission.GET_NETWORK_INFO`。
- WebView 关闭文件访问，禁止混合内容，拒绝所有网页权限请求。
- 只允许当前主机 Origin 与 `about:blank` 在 ArkWeb 内导航；其他 `http://`、`https://` 链接交给系统浏览器。
- 跨 Origin 扫码时由原生确认后切换主机，旧页面不会收到新主机 Secret。
