# HarmonyOS 签名

本目录只存放本地签名材料的说明，签名文件本身不进入 Git。

## 本地签名步骤

1. 在 DevEco Studio 中打开 `clients/harmonyos`。
2. 进入 **File → Project Structure → Signing Configs**，勾选自动签名并登录华为开发者账号。
3. DevEco Studio 会把签名配置写入被忽略的 `build-profile.json5`，并把证书写入本目录。
4. DevEco Studio 同时生成 `.sign/sign-config.json5`，其中签名方案名为 `default`，与 `products[0]` 的 `"signingConfig": "default"` 对应；构建产物为 `entry-default-signed.hap`。
5. 未配置签名时仍可执行 `hvigorw assembleHap`，hvigor 跳过签名并只产出 `entry-default-unsigned.hap`。

## 不进入 Git 的文件

`.p12`、`.p7b`、`.cer`、`.pem`、`.csr`、`.jks`、`.sign/`、`.idea/` 以及 `build-profile.json5` 均由根目录 `.gitignore` 忽略。仓库只跟踪 `build-profile.example.json5`，其中 `signingConfigs` 为空数组，`products[0].signingConfig` 为 `default`。
