import { common, ConfigurationConstant } from '@kit.AbilityKit';
import { webview } from '@kit.ArkWeb';
import { scanBarcode, scanCore } from '@kit.ScanKit';
import { BusinessError } from '@kit.BasicServicesKit';
import { hilog } from '@kit.PerformanceAnalysisKit';
import { HostEntry, HostStore, isPlaintextHttp, normalizeCanonicalOrigin, originOfUrl, parsePairPayload } from '../model/HostConfig';
import { probeReachableOrigin } from '../model/OriginProbe';
import { TokenVault } from '../security/TokenVault';
import {
  NATIVE_ASYNC_METHODS,
  NATIVE_BRIDGE_NAME,
  NATIVE_SYNC_METHODS,
  NativeBridge,
  NativeBridgeHost,
} from '../bridge/NativeBridge';
import { AppContextHolder, EntryAbilityHolder } from '../entryability/EntryAbility';

const PAPER = '#FAF9F5';
const INK = '#191816';
const MUTED = '#6B665C';
const LINE = '#DED8CC';
const CARD = '#FFFDF8';
const ACCENT = '#B4532A';
const DARK_PAPER = '#191816';
const DARK_INK = '#F1EDE4';
const DARK_CARD = '#232120';
const DARK_LINE = '#3A3631';
const BACK_TIMEOUT_MS = 250;
const BACK_EXIT_WINDOW_MS = 2000;
const LOG_DOMAIN = 0x0A10;
const LOG_TAG = 'WeClawShell';

@Entry
@Component
struct Index {
  @State private hosts: HostEntry[] = [];
  @State private currentOrigin: string = '';
  @State private panelVisible: boolean = true;
  @State private hasLoadedWeb: boolean = false;
  @State private offlineVisible: boolean = false;
  @State private offlineOrigin: string = '';
  @State private manualOrigin: string = '';
  @State private manualName: string = '';
  @State private notice: string = '';
  @State private busy: boolean = false;
  @State private darkMode: boolean = false;
  @State private assetsReady: boolean = false;
  @State private offlineDetail: string = '';
  @State private backExitHintVisible: boolean = false;

  private controller: webview.WebviewController = new webview.WebviewController();
  private hostStore: HostStore | null = null;
  private vault: TokenVault = new TokenVault();
  private bridge: NativeBridge = new NativeBridge(new NativeBridgeHost(), this.vault);
  private abilityContext: common.UIAbilityContext | null = null;
  private registered: boolean = false;
  private loadFailed: boolean = false;
  private backInFlight: boolean = false;
  private controllerAttached: boolean = false;
  private pendingLoadUrl: string = '';
  private lastBackExitAt: number = 0;
  private backExitTimer: number = -1;

  aboutToAppear(): void {
    const hostContext = this.getUIContext().getHostContext();
    const context = hostContext !== undefined ? hostContext as common.UIAbilityContext : AppContextHolder.get();
    if (context === null) {
      this.abilityContext = null;
      this.hostStore = null;
      this.assetsReady = true;
      this.panelVisible = true;
      this.notice = '应用上下文不可用，请重新启动轻壳';
      return;
    }
    this.abilityContext = context;
    AppContextHolder.set(context);
    try {
      this.hostStore = new HostStore(context);
      this.currentOrigin = this.hostStore.currentOrigin();
      this.refreshHosts();
      if (this.hostStore.isCorrupt()) {
        this.notice = '本地主机配置已损坏，已重置为空列表';
      }
      this.panelVisible = true;
    } catch {
      this.hostStore = null;
      this.hosts = [];
      this.currentOrigin = '';
      this.panelVisible = true;
      this.notice = '本地主机配置不可用，请重新添加主机';
    }
    this.darkMode = context.config.colorMode === ConfigurationConstant.ColorMode.COLOR_MODE_DARK;
    this.assetsReady = true;
    this.wireBridge();
    EntryAbilityHolder.setForegroundListener(() => {
      this.handleForeground();
    });
    const ability = EntryAbilityHolder.get();
    if (ability !== null) {
      ability.updateStatusBarStyle(this.darkMode ? 'dark' : 'light');
    }
  }

  aboutToDisappear(): void {
    this.clearBackExitHint();
    try {
      this.controller.deleteJavaScriptRegister(NATIVE_BRIDGE_NAME);
    } catch {
      // 页面销毁时注册可能已经被回收。
    }
    this.registered = false;
    this.controllerAttached = false;
    EntryAbilityHolder.setForegroundListener(null);
  }

  onBackPress(): boolean {
    if (this.panelVisible && this.hasLoadedWeb && this.currentOrigin !== '') {
      this.panelVisible = false;
      return true;
    }
    if (!this.hasLoadedWeb || this.currentOrigin === '') {
      return false;
    }
    if (this.backInFlight) {
      return true;
    }
    this.backInFlight = true;
    void this.handleBack().finally(() => {
      this.backInFlight = false;
    });
    return true;
  }

  private async handleBack(): Promise<void> {
    const consumed = await this.consumePageBack();
    if (consumed) {
      return;
    }
    let canGoBack = false;
    try {
      canGoBack = this.controller.accessBackward();
      if (canGoBack) {
        this.controller.backward();
      }
    } catch {
      canGoBack = false;
    }
    if (canGoBack) {
      return;
    }
    if (this.lastBackExitAt > 0 && Date.now() - this.lastBackExitAt <= BACK_EXIT_WINDOW_MS) {
      this.clearBackExitHint();
      const context = this.abilityContext;
      if (context === null) {
        return;
      }
      try {
        await context.terminateSelf();
      } catch {
        // 退出请求失败时保留当前页面。
      }
      return;
    }
    if (this.abilityContext === null) {
      return;
    }
    this.lastBackExitAt = Date.now();
    this.backExitHintVisible = true;
    if (this.backExitTimer !== -1) {
      clearTimeout(this.backExitTimer);
    }
    this.backExitTimer = setTimeout(() => {
      this.backExitTimer = -1;
      this.backExitHintVisible = false;
      this.lastBackExitAt = 0;
    }, BACK_EXIT_WINDOW_MS);
  }

  private clearBackExitHint(): void {
    if (this.backExitTimer !== -1) {
      clearTimeout(this.backExitTimer);
      this.backExitTimer = -1;
    }
    this.backExitHintVisible = false;
    this.lastBackExitAt = 0;
  }

  private async consumePageBack(): Promise<boolean> {
    try {
      const result = await this.withTimeout(
        this.controller.runJavaScript(
          'typeof window.__WeClawMobileBack === "function" ? window.__WeClawMobileBack() : false',
        ),
        BACK_TIMEOUT_MS,
      );
      return String(result || '').trim() === 'true';
    } catch {
      return false;
    }
  }

  private withTimeout<T>(task: Promise<T>, timeoutMs: number): Promise<T | null> {
    return new Promise<T | null>((resolve) => {
      let settled = false;
      const timer = setTimeout(() => {
        if (settled) {
          return;
        }
        settled = true;
        resolve(null);
      }, timeoutMs);
      task.then((value: T) => {
        if (settled) {
          return;
        }
        settled = true;
        clearTimeout(timer);
        resolve(value);
      }).catch(() => {
        if (settled) {
          return;
        }
        settled = true;
        clearTimeout(timer);
        resolve(null);
      });
    });
  }

  private wireBridge(): void {
    const host = this.bridgeHostInstance;
    host.contextProvider = () => this.abilityContext;
    host.activeOriginProvider = () => this.currentOrigin;
    host.currentWebOriginProvider = () => {
      try {
        return this.controller.getUrl();
      } catch {
        return '';
      }
    };
    host.switchHostHandler = async (
      origin: string,
      secret: string,
      origins: string[],
      skipPlaintextConfirm: boolean,
    ): Promise<void> => {
      const candidates = origins.length > 0 ? origins : [origin];
      if (!skipPlaintextConfirm && !(await this.confirmPlaintext(origin))) {
        throw new Error('已取消明文 HTTP 主机加载');
      }
      if (!this.saveCandidateHosts(candidates, origin)) {
        throw new Error(this.notice || '主机保存失败');
      }
      const loaded = await this.loadHost(origin, secret, true);
      if (!loaded) {
        throw new Error('已取消切换主机');
      }
    };
    host.candidateStoreHandler = (origins: string[], selectedOrigin: string) => {
      this.saveCandidateHosts(origins, selectedOrigin);
    };
    host.noticeHandler = (message: string) => {
      this.notify(message);
    };
    host.hostSwitcherHandler = () => {
      this.openHostPanel();
    };
    host.statusBarHandler = (style: string) => {
      const ability = EntryAbilityHolder.get();
      if (ability !== null) {
        ability.updateStatusBarStyle(style);
      }
    };
    host.networkStateHandler = (state: string, _baseUrl: string) => {
      if (state === 'online') {
        this.offlineVisible = false;
      } else if (state === 'offline') {
        this.showOffline(this.currentOrigin);
      }
    };
    host.confirmHandler = (title: string, message: string) => this.confirm(title, message);
    this.bridge = new NativeBridge(host, this.vault);
    this.registered = false;
  }

  private bridgeHostInstance: NativeBridgeHost = new NativeBridgeHost();

  private palette(): string {
    return this.darkMode ? DARK_PAPER : PAPER;
  }

  private ink(): string {
    return this.darkMode ? DARK_INK : INK;
  }

  private cardColor(): string {
    return this.darkMode ? DARK_CARD : CARD;
  }

  private lineColor(): string {
    return this.darkMode ? DARK_LINE : LINE;
  }

  private showOffline(origin: string): void {
    this.offlineOrigin = origin;
    this.offlineVisible = true;
    this.panelVisible = false;
  }

  private notify(message: string): void {
    this.notice = message;
    try {
      this.getUIContext().getPromptAction().showToast({ message: message });
    } catch {
      // Toast 展示失败不影响主流程。
    }
  }

  private openHostPanel(): void {
    this.clearBackExitHint();
    this.panelVisible = true;
    this.notice = '';
  }

  private refreshHosts(): void {
    if (this.hostStore === null) {
      return;
    }
    this.currentOrigin = this.hostStore.currentOrigin();
    const list = this.hostStore.hosts();
    list.sort((left: HostEntry, right: HostEntry) => {
      if (left.origin === this.currentOrigin && right.origin !== this.currentOrigin) {
        return -1;
      }
      if (right.origin === this.currentOrigin && left.origin !== this.currentOrigin) {
        return 1;
      }
      if (right.lastUsedAt !== left.lastUsedAt) {
        return right.lastUsedAt - left.lastUsedAt;
      }
      return left.origin.localeCompare(right.origin);
    });
    this.hosts = list;
  }

  private saveCandidateHosts(origins: string[], selectedOrigin: string): boolean {
    if (this.hostStore === null) {
      this.notice = '本地主机配置不可用';
      return false;
    }
    try {
      this.hostStore.addCandidateHosts(origins, selectedOrigin);
    } catch {
      this.notice = '主机保存失败';
      return false;
    }
    this.refreshHosts();
    return true;
  }

  private async confirm(title: string, message: string): Promise<boolean> {
    try {
      const result = await this.getUIContext().getPromptAction().showDialog({
        title: title,
        message: message,
        buttons: [
          { text: '取消', color: MUTED },
          { text: '继续', color: ACCENT },
        ],
      });
      return result.index === 1;
    } catch {
      return false;
    }
  }

  private async confirmPlaintext(origin: string): Promise<boolean> {
    if (!isPlaintextHttp(origin)) {
      return true;
    }
    return this.confirm(
      '使用明文 HTTP？',
      `${origin} 使用明文 HTTP，链路内容可能被同网段设备读取。请仅在可信网络中使用。`,
    );
  }

  private async loadHost(origin: string, secret: string, skipPlaintextConfirm: boolean = false): Promise<boolean> {
    const normalized = normalizeCanonicalOrigin(origin);
    if (normalized === '') {
      this.notice = '主机地址无效';
      this.panelVisible = true;
      return false;
    }
    if (!skipPlaintextConfirm && !(await this.confirmPlaintext(normalized))) {
      this.notice = '已取消明文 HTTP 主机加载';
      this.panelVisible = true;
      return false;
    }
    if (this.hostStore === null) {
      this.notice = '本地主机配置不可用';
      this.panelVisible = true;
      return false;
    }
    if (this.controllerAttached) {
      try {
        this.controller.stop();
        webview.WebCookieManager.clearAllCookiesSync();
      } catch {
        this.notice = '清理旧会话失败，已中止切换主机';
        this.panelVisible = true;
        return false;
      }
    } else {
      try {
        webview.WebCookieManager.clearAllCookiesSync();
      } catch {
        this.notice = '清理旧会话失败，已中止切换主机';
        this.panelVisible = true;
        return false;
      }
    }
    try {
      if (this.hostStore.hasHost(normalized)) {
        this.hostStore.setCurrent(normalized);
      } else {
        this.hostStore.addHost(normalized, '');
      }
      this.refreshHosts();
    } catch {
      this.notice = '主机保存失败';
      this.panelVisible = true;
      return false;
    }
    this.currentOrigin = normalized;
    this.offlineVisible = false;
    this.panelVisible = false;
    this.loadFailed = false;
    this.hasLoadedWeb = true;
    const target = secret === '' ? `${normalized}/` : `${normalized}/#pair=${encodeURIComponent(secret)}`;
    if (!this.controllerAttached) {
      this.pendingLoadUrl = target;
      return true;
    }
    try {
      this.controller.loadUrl(target);
    } catch {
      this.showOffline(normalized);
    }
    return true;
  }

  private connectHost(host: HostEntry): void {
    if (this.busy) {
      return;
    }
    if (this.hasLoadedWeb && host.origin === this.currentOrigin) {
      this.offlineVisible = false;
      this.panelVisible = false;
      return;
    }
    void this.loadHost(host.origin, '');
  }

  private removeHost(host: HostEntry): void {
    if (this.hostStore === null) {
      return;
    }
    const wasCurrent = host.origin === this.currentOrigin;
    try {
      this.hostStore.removeHost(host.origin);
    } catch {
      this.notice = '删除主机失败';
      return;
    }
    try {
      this.vault.clearToken(host.origin);
    } catch {
      this.notice = '主机已删除，但本地凭据清理失败';
    }
    this.refreshHosts();
    if (!wasCurrent) {
      return;
    }
    if (this.controllerAttached) {
      try {
        this.controller.stop();
        webview.WebCookieManager.clearAllCookiesSync();
      } catch {
        this.notice = '主机已删除，但清理旧会话失败，已中止切换主机';
        this.offlineVisible = false;
        this.panelVisible = true;
        this.pendingLoadUrl = '';
        return;
      }
    } else {
      try {
        webview.WebCookieManager.clearAllCookiesSync();
      } catch {
        this.notice = '主机已删除，但清理旧会话失败，已中止切换主机';
        this.offlineVisible = false;
        this.panelVisible = true;
        this.pendingLoadUrl = '';
        return;
      }
    }
    this.offlineVisible = false;
    this.loadFailed = false;
    this.offlineDetail = '';
    if (this.currentOrigin === '') {
      this.pendingLoadUrl = '';
      if (this.controllerAttached) {
        try {
          this.controller.loadUrl('about:blank');
        } catch {
          // 控制器已挂载但导航失败时保持主机面板。
        }
      }
      this.panelVisible = true;
      return;
    }
    if (!this.controllerAttached) {
      this.pendingLoadUrl = `${this.currentOrigin}/`;
      this.panelVisible = false;
      return;
    }
    this.panelVisible = false;
    try {
      this.controller.loadUrl(`${this.currentOrigin}/`);
    } catch {
      this.showOffline(this.currentOrigin);
    }
  }

  private async addManualHost(): Promise<void> {
    const origin = normalizeCanonicalOrigin(this.manualOrigin);
    if (origin === '') {
      this.notice = '请输入 http:// 或 https:// 开头的根地址';
      return;
    }
    if (!(await this.confirmPlaintext(origin))) {
      this.notice = '已取消添加明文 HTTP 主机';
      return;
    }
    if (this.hostStore === null) {
      this.notice = '本地主机配置不可用';
      return;
    }
    try {
      this.hostStore.addHost(origin, this.manualName);
    } catch {
      this.notice = '主机保存失败';
      return;
    }
    this.manualOrigin = '';
    this.manualName = '';
    this.refreshHosts();
    await this.loadHost(origin, '', true);
  }

  private async scanDirect(): Promise<void> {
    const context = this.abilityContext;
    if (context === null || this.busy) {
      return;
    }
    this.busy = true;
    this.notice = '';
    let raw = '';
    try {
      const options: scanBarcode.ScanOptions = {
        scanTypes: [scanCore.ScanType.QR_CODE],
        enableMultiMode: false,
        enableAlbum: true,
      };
      const result = await scanBarcode.startScanForResult(context, options);
      raw = String(result.originalValue || '').trim();
    } catch {
      this.notice = '扫码未完成或已取消';
      this.busy = false;
      return;
    }
    this.busy = false;
    const payload = parsePairPayload(raw);
    if (payload === null) {
      this.notice = '二维码内容无效';
      return;
    }
    if (payload.origin === '') {
      this.notice = '该二维码不含主机地址，请在网页中输入配对短码';
      return;
    }
    const candidates = payload.origins.length > 0 ? payload.origins : [payload.origin];
    let selectedOrigin = payload.origin;
    if (candidates.length > 1) {
      this.busy = true;
      try {
        selectedOrigin = await probeReachableOrigin(candidates);
      } finally {
        this.busy = false;
      }
      if (selectedOrigin === '') {
        this.notice = '未探测到可用的 WeClaw 服务，请确认 Wi-Fi 或 MeshArc / Tailscale 已连接';
        return;
      }
    }
    if (!(await this.confirmPlaintext(selectedOrigin))) {
      this.notice = '已取消明文 HTTP 主机加载';
      return;
    }
    if (!this.saveCandidateHosts(candidates, selectedOrigin)) {
      return;
    }
    await this.loadHost(selectedOrigin, payload.secret, true);
  }

  private registerBridge(): void {
    if (this.registered) {
      return;
    }
    try {
      this.controller.registerJavaScriptProxy(
        this.bridge,
        NATIVE_BRIDGE_NAME,
        NATIVE_SYNC_METHODS,
        NATIVE_ASYNC_METHODS,
      );
      this.registered = true;
    } catch {
      this.registered = false;
    }
  }

  private attachWebView(): void {
    this.controllerAttached = true;
    let cookiesCleared = true;
    try {
      webview.WebCookieManager.clearAllCookiesSync();
    } catch {
      cookiesCleared = false;
      this.notice = '清理旧会话失败，已中止加载当前主机';
    }
    this.registerBridge();
    const pending = this.pendingLoadUrl;
    this.pendingLoadUrl = '';
    if (!cookiesCleared) {
      this.panelVisible = true;
      this.offlineVisible = false;
      return;
    }
    if (!this.hasLoadedWeb && pending === '') {
      return;
    }
    const target = pending !== '' ? pending : (this.currentOrigin !== '' ? `${this.currentOrigin}/` : '');
    if (target === '') {
      return;
    }
    this.hasLoadedWeb = true;
    try {
      this.controller.loadUrl(target);
    } catch {
      this.showOffline(this.currentOrigin);
    }
  }

  private interceptLoad(url: string): boolean {
    const text = String(url || '').trim();
    if (text === '' || text === 'about:blank') {
      return false;
    }
    const lowered = text.toLowerCase();
    if (lowered.startsWith('http://') || lowered.startsWith('https://')) {
      const origin = originOfUrl(text);
      if (origin !== '' && origin === this.currentOrigin) {
        return false;
      }
      const context = this.abilityContext;
      if (context !== null) {
        context.openLink(text, { appLinkingOnly: false }).catch((_error: BusinessError) => {
          this.notice = '无法在系统浏览器打开该链接';
        });
      }
      return true;
    }
    return true;
  }

  private retryCurrentHost(): void {
    if (this.currentOrigin === '') {
      this.openHostPanel();
      return;
    }
    this.offlineVisible = false;
    this.loadFailed = false;
    this.offlineDetail = '';
    try {
      this.controller.loadUrl(`${this.currentOrigin}/`);
    } catch {
      this.showOffline(this.currentOrigin);
    }
  }

  private handleForeground(): void {
    this.clearBackExitHint();
    if (this.currentOrigin === '' || this.panelVisible) {
      return;
    }
    if (!this.offlineVisible && !this.loadFailed) {
      return;
    }
    hilog.info(LOG_DOMAIN, LOG_TAG, 'foreground retry current host');
    this.retryCurrentHost();
  }

  private isCurrentHostUrl(raw: string): boolean {
    const text = String(raw || '').trim();
    if (text === '' || text === 'about:blank') {
      return false;
    }
    return originOfUrl(text) === this.currentOrigin;
  }

  private showHttpFailure(code: number): void {
    this.loadFailed = true;
    this.offlineDetail = `HTTP ${code}`;
    hilog.error(LOG_DOMAIN, LOG_TAG, 'main frame http failure: code=%{public}d origin=%{public}s', code, this.currentOrigin);
    this.showOffline(this.currentOrigin);
  }

  private showNetworkFailure(code: number, info: string): void {
    this.loadFailed = true;
    const raw = String(info || '').trim();
    const safeInfo = /^[A-Za-z0-9_:-]{1,64}$/.test(raw) ? raw : '';
    this.offlineDetail = safeInfo !== '' ? `${safeInfo} (${code})` : `网络错误 ${code}`;
    hilog.error(LOG_DOMAIN, LOG_TAG, 'main frame load failure: code=%{public}d origin=%{public}s', code, this.currentOrigin);
    this.showOffline(this.currentOrigin);
  }

  private hostTokenLabel(host: HostEntry): string {
    try {
      return this.vault.hasToken(host.origin) ? '已配对' : '未配对';
    } catch {
      return '凭据不可读';
    }
  }

  private hostTimeLabel(host: HostEntry): string {
    if (!host.lastUsedAt || host.lastUsedAt <= 0) {
      return '尚未使用';
    }
    const date = new Date(host.lastUsedAt);
    const month = `${date.getMonth() + 1}`.padStart(2, '0');
    const day = `${date.getDate()}`.padStart(2, '0');
    const hour = `${date.getHours()}`.padStart(2, '0');
    const minute = `${date.getMinutes()}`.padStart(2, '0');
    return `${month}-${day} ${hour}:${minute}`;
  }

  private hostName(host: HostEntry): string {
    return host.displayName !== '' ? host.displayName : host.origin;
  }

  @Builder
  private chip(text: string, tone: 'quiet' | 'accent') {
    Text(text)
      .fontSize(12)
      .fontColor(tone === 'accent' ? ACCENT : this.ink())
      .backgroundColor(tone === 'accent' ? '#F4E4DA' : this.cardColor())
      .borderRadius(8)
      .padding({ left: 8, right: 8, top: 3, bottom: 3 })
      .border({ width: 1, color: this.lineColor() })
  }

  @Builder
  private primaryButton(label: string, action: () => void) {
    Button(label)
      .fontColor('#FFFDF8')
      .backgroundColor(ACCENT)
      .borderRadius(12)
      .height(46)
      .width('100%')
      .enabled(!this.busy)
      .onClick(action)
  }

  @Builder
  private hostRow(host: HostEntry) {
    Column({ space: 6 }) {
      Column({ space: 6 }) {
        Row() {
          Text(this.hostName(host))
            .fontSize(16)
            .fontWeight(FontWeight.Medium)
            .fontColor(this.ink())
            .layoutWeight(1)
            .maxLines(1)
            .textOverflow({ overflow: TextOverflow.Ellipsis })
          if (host.lastUsedAt > 0 && this.hosts.length > 0 && host.origin === this.hosts[0].origin) {
            this.chip('上次使用', 'quiet')
          }
          this.chip(this.hostTokenLabel(host), host.origin === this.currentOrigin ? 'accent' : 'quiet')
        }
        .width('100%')

        Text(host.origin)
          .fontSize(12)
          .fontColor(MUTED)
          .width('100%')
          .maxLines(1)
          .textOverflow({ overflow: TextOverflow.Ellipsis })

        Text(`最近使用 ${this.hostTimeLabel(host)}`)
          .fontSize(12)
          .fontColor(MUTED)
          .width('100%')
      }
      .width('100%')
      .onClick(() => this.connectHost(host))

      Row() {
        if (host.origin === this.currentOrigin) {
          Text('当前主机')
            .fontSize(12)
            .fontColor(ACCENT)
            .layoutWeight(1)
        } else {
          Blank()
        }
        Button('删除')
          .fontSize(13)
          .height(32)
          .backgroundColor('#00000000')
          .fontColor(MUTED)
          .onClick(() => this.removeHost(host))
      }
      .width('100%')
    }
    .width('100%')
    .padding(14)
    .backgroundColor(this.cardColor())
    .borderRadius(14)
    .border({ width: 1, color: this.lineColor() })
  }

  @Builder
  private hostPanel() {
    Column() {
      Scroll() {
        Column({ space: 14 }) {
          Text('WeClaw')
            .fontSize(28)
            .fontWeight(FontWeight.Bold)
            .fontColor(this.ink())
          Text('连接一台运行 WeClaw 的主机，配对后由网页接管全部操作。')
            .fontSize(13)
            .fontColor(MUTED)
            .width('100%')

          if (this.hosts.length > 0) {
            Text('已保存主机')
              .fontSize(14)
              .fontWeight(FontWeight.Medium)
              .fontColor(this.ink())
              .width('100%')
            ForEach(this.hosts, (host: HostEntry) => {
              this.hostRow(host)
            }, (host: HostEntry) => host.origin)
          }

          this.primaryButton(this.busy ? '正在扫码…' : '扫码直接连接', () => {
            void this.scanDirect();
          })

          if (this.notice !== '') {
            Text(this.notice)
              .fontSize(12)
              .fontColor(ACCENT)
              .width('100%')
          }

          Column({ space: 8 }) {
            Text('手动添加主机')
              .fontSize(14)
              .fontWeight(FontWeight.Medium)
              .fontColor(this.ink())
              .width('100%')
            TextInput({ text: $$this.manualOrigin, placeholder: 'http://10.0.0.10:18012' })
              .height(44)
              .backgroundColor(this.cardColor())
              .borderRadius(10)
              .border({ width: 1, color: this.lineColor() })
              .onChange((value: string) => {
                this.manualOrigin = value;
              })
            TextInput({ text: $$this.manualName, placeholder: '备注名（可选）' })
              .height(44)
              .backgroundColor(this.cardColor())
              .borderRadius(10)
              .border({ width: 1, color: this.lineColor() })
              .onChange((value: string) => {
                this.manualName = value;
              })
            Button('保存并连接')
              .height(42)
              .width('100%')
              .fontColor(this.ink())
              .backgroundColor(this.cardColor())
              .borderRadius(10)
              .border({ width: 1, color: this.lineColor() })
              .onClick(() => {
                void this.addManualHost();
              })
          }
          .width('100%')

          if (this.hasLoadedWeb && this.currentOrigin !== '') {
            Button('返回当前网页')
              .height(40)
              .width('100%')
              .fontColor(MUTED)
              .backgroundColor('#00000000')
              .onClick(() => {
                this.panelVisible = false;
              })
          }
        }
        .width('100%')
        .padding({ left: 20, right: 20, top: 28, bottom: 32 })
      }
      .width('100%')
      .height('100%')
      .scrollBar(BarState.Off)
    }
    .width('100%')
    .height('100%')
    .backgroundColor(this.palette())
  }

  @Builder
  private offlinePanel() {
    Column({ space: 14 }) {
      Text('无法连接目标主机')
        .fontSize(22)
        .fontWeight(FontWeight.Bold)
        .fontColor(this.ink())
      Text('请检查手机网络，并确认 MeshArc / Tailscale 已连接。')
        .fontSize(13)
        .fontColor(MUTED)
        .width('100%')
      Text(this.offlineOrigin !== '' ? this.offlineOrigin : this.currentOrigin)
        .fontSize(12)
        .fontColor(ACCENT)
        .width('100%')
        .maxLines(2)
      if (this.offlineDetail !== '') {
        Text(this.offlineDetail)
          .fontSize(12)
          .fontColor(MUTED)
          .width('100%')
          .maxLines(3)
      }
      if (this.notice !== '') {
        Text(this.notice)
          .fontSize(12)
          .fontColor(ACCENT)
          .width('100%')
          .maxLines(3)
      }
      this.primaryButton('重新尝试', () => this.retryCurrentHost())
      Row({ space: 10 }) {
        Button('扫码连接')
          .height(42)
          .layoutWeight(1)
          .fontColor(this.ink())
          .backgroundColor(this.cardColor())
          .borderRadius(10)
          .border({ width: 1, color: this.lineColor() })
          .enabled(!this.busy)
          .onClick(() => {
            void this.scanDirect();
          })
        Button('切换主机')
          .height(42)
          .layoutWeight(1)
          .fontColor(this.ink())
          .backgroundColor(this.cardColor())
          .borderRadius(10)
          .border({ width: 1, color: this.lineColor() })
          .onClick(() => this.openHostPanel())
      }
      .width('100%')
    }
    .width('86%')
    .padding(20)
    .backgroundColor(this.cardColor())
    .borderRadius(18)
    .border({ width: 1, color: this.lineColor() })
  }

  build() {
    Stack() {
      if (this.assetsReady) {
        Web({ src: '', controller: this.controller })
          .javaScriptAccess(true)
          .zoomAccess(false)
          .domStorageAccess(true)
          .mixedMode(MixedMode.None)
          .fileAccess(false)
          .backgroundColor(this.palette())
          .width('100%')
          .height('100%')
          .onControllerAttached(() => {
            this.attachWebView();
          })
          .onLoadIntercept((event: OnLoadInterceptEvent) => {
            return this.interceptLoad(event.data.getRequestUrl());
          })
          .onPermissionRequest((event: OnPermissionRequestEvent) => {
            event.request.deny();
          })
          .onPageBegin((event: OnPageBeginEvent) => {
            this.clearBackExitHint();
            if (!this.isCurrentHostUrl(event.url)) {
              return;
            }
            this.loadFailed = false;
          })
          .onPageEnd((event: OnPageEndEvent) => {
            if (!this.isCurrentHostUrl(event.url)) {
              return;
            }
            if (!this.loadFailed && originOfUrl(event.url) === this.currentOrigin) {
              this.offlineDetail = '';
              this.offlineVisible = false;
            }
          })
          .onErrorReceive((event: OnErrorReceiveEvent) => {
            if (!event.request.isMainFrame()) {
              return;
            }
            if (!this.isCurrentHostUrl(event.request.getRequestUrl())) {
              return;
            }
            this.showNetworkFailure(event.error.getErrorCode(), event.error.getErrorInfo());
          })
          .onHttpErrorReceive((event: OnHttpErrorReceiveEvent) => {
            if (!event.request.isMainFrame()) {
              return;
            }
            if (!this.isCurrentHostUrl(event.request.getRequestUrl())) {
              return;
            }
            const code = event.response.getResponseCode();
            if (code >= 400) {
              this.showHttpFailure(code);
            }
          })
          .onConsole((event: OnConsoleEvent) => {
            const message = event.message;
            if (message.getMessageLevel() !== MessageLevel.Error) {
              return false;
            }
            hilog.error(LOG_DOMAIN, LOG_TAG, 'console error at line=%{public}d', message.getLineNumber());
            return false;
          })
      }

      if (this.panelVisible) {
        this.hostPanel()
      } else if (this.offlineVisible) {
        Column() {
          this.offlinePanel()
        }
        .width('100%')
        .height('100%')
        .justifyContent(FlexAlign.Center)
        .alignItems(HorizontalAlign.Center)
        .backgroundColor(this.palette())
      }

      if (this.backExitHintVisible) {
        Column() {
          Text('再返回一次退出 WeClaw')
            .fontSize(13)
            .fontWeight(FontWeight.Medium)
            .fontColor(DARK_INK)
            .padding({ left: 16, right: 16, top: 9, bottom: 9 })
            .backgroundColor('#CC191816')
            .borderRadius(18)
        }
        .width('100%')
        .height('100%')
        .justifyContent(FlexAlign.End)
        .alignItems(HorizontalAlign.Center)
        .padding({ bottom: 48 })
        .hitTestBehavior(HitTestMode.None)
      }
    }
    .width('100%')
    .height('100%')
    .backgroundColor(this.palette())
  }
}
