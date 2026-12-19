import { scanBarcode, scanCore } from '@kit.ScanKit';
import { common } from '@kit.AbilityKit';
import { isPlaintextHttp, normalizeCanonicalOrigin, originOfUrl, PairPayload, parsePairPayload } from '../model/HostConfig';
import { probeReachableOrigin } from '../model/OriginProbe';
import { TokenVault } from '../security/TokenVault';

export const NATIVE_BRIDGE_NAME = 'WeClawNative';

export const NATIVE_SYNC_METHODS: string[] = [
  'getPlatform',
  'getBaseUrl',
  'getToken',
  'setToken',
  'clearToken',
  'openHostSwitcher',
  'setStatusBarStyle',
  'notifyNetworkState',
  'scanPairQR',
];

// asyncMethodList 为单向派发，无法回传结果；scanPairQR 必须留在 methodList 才能把 Promise 结果交给页面。
export const NATIVE_ASYNC_METHODS: string[] = [];

export class NativeBridgeHost {
  contextProvider: () => common.UIAbilityContext | null = () => null;
  activeOriginProvider: () => string = () => '';
  currentWebOriginProvider: () => string = () => '';
  switchHostHandler: (origin: string, secret: string, origins: string[], skipPlaintextConfirm: boolean) => Promise<void> = async () => {};
  candidateStoreHandler: (origins: string[], selectedOrigin: string) => void = () => {};
  noticeHandler: (message: string) => void = () => {};
  hostSwitcherHandler: () => void = () => {};
  statusBarHandler: (style: string) => void = () => {};
  networkStateHandler: (state: string, baseUrl: string) => void = () => {};
  confirmHandler: (title: string, message: string) => Promise<boolean> = async () => false;
}

export class NativeBridge {
  private host: NativeBridgeHost;
  private vault: TokenVault;
  private scanPending: boolean = false;

  constructor(host: NativeBridgeHost, vault: TokenVault) {
    this.host = host;
    this.vault = vault;
  }

  private originMatches(): boolean {
    const active = this.host.activeOriginProvider();
    if (active === '') {
      return false;
    }
    return originOfUrl(this.host.currentWebOriginProvider()) === active;
  }

  private baseUrlFor(origin: string): string {
    return origin;
  }

  getPlatform(): string {
    if (!this.originMatches()) {
      return '';
    }
    return 'harmony';
  }

  getBaseUrl(): string {
    const active = this.host.activeOriginProvider();
    if (active === '' || !this.originMatches()) {
      return '';
    }
    return this.baseUrlFor(active);
  }

  getToken(): string {
    const active = this.host.activeOriginProvider();
    if (active === '' || !this.originMatches()) {
      return '';
    }
    try {
      return this.vault.getToken(active);
    } catch {
      return '';
    }
  }

  setToken(token: string, baseUrl: string): void {
    const active = this.host.activeOriginProvider();
    if (active === '' || !this.originMatches()) {
      throw new Error('Origin 不匹配，拒绝写入设备令牌');
    }
    const requested = normalizeCanonicalOrigin(String(baseUrl || ''));
    if (requested !== '' && requested !== active) {
      throw new Error('Origin 不匹配，拒绝写入设备令牌');
    }
    const value = String(token || '').trim();
    if (value === '') {
      throw new Error('设备令牌无效');
    }
    this.vault.setToken(active, value);
  }

  clearToken(): void {
    const active = this.host.activeOriginProvider();
    if (active === '' || !this.originMatches()) {
      return;
    }
    this.vault.clearToken(active);
  }

  openHostSwitcher(): void {
    if (!this.originMatches()) {
      return;
    }
    this.host.hostSwitcherHandler();
  }

  setStatusBarStyle(style: string): void {
    if (!this.originMatches()) {
      return;
    }
    const normalized = String(style || '').toLowerCase() === 'dark' ? 'dark' : 'light';
    this.host.statusBarHandler(normalized);
  }

  notifyNetworkState(state: string, baseUrl: string): void {
    const active = this.host.activeOriginProvider();
    const normalized = String(state || '').toLowerCase();
    if (normalized !== 'online' && normalized !== 'offline') {
      return;
    }
    if (active === '' || !this.originMatches()) {
      return;
    }
    const requested = normalizeCanonicalOrigin(String(baseUrl || ''));
    if (requested !== '' && requested !== active) {
      return;
    }
    this.host.networkStateHandler(normalized, this.baseUrlFor(active));
  }

  private pairPayloadText(payload: PairPayload): string {
    if (payload.secret !== '') {
      const pairIdPart = payload.pairId !== '' ? `&pairId=${encodeURIComponent(payload.pairId)}` : '';
      return `#pair=${encodeURIComponent(payload.secret)}${pairIdPart}`;
    }
    if (payload.pairId !== '') {
      return `#pairId=${encodeURIComponent(payload.pairId)}`;
    }
    return payload.code;
  }

  async scanPairQR(): Promise<string> {
    if (!this.originMatches()) {
      throw new Error('Origin 不匹配，拒绝扫码');
    }
    const context = this.host.contextProvider();
    if (context === null) {
      throw new Error('应用上下文不可用');
    }
    if (this.scanPending) {
      throw new Error('扫码已在进行中');
    }
    this.scanPending = true;
    let raw = '';
    try {
      const options: scanBarcode.ScanOptions = {
        scanTypes: [scanCore.ScanType.QR_CODE],
        enableMultiMode: false,
        enableAlbum: true,
      };
      const result = await scanBarcode.startScanForResult(context, options);
      raw = String(result.originalValue || '').trim();
    } catch (error) {
      this.scanPending = false;
      throw error as Error;
    }
    this.scanPending = false;
    if (raw === '') {
      throw new Error('扫码结果为空');
    }
    const payload = parsePairPayload(raw);
    if (payload === null) {
      throw new Error('二维码内容无效');
    }
    const activeOrigin = this.host.activeOriginProvider();
    const candidates = payload.origins.length > 0
      ? payload.origins
      : (payload.origin !== '' ? [payload.origin] : []);
    if (candidates.length === 0) {
      const text = this.pairPayloadText(payload);
      if (text === '') {
        throw new Error('二维码内容无效');
      }
      return text;
    }
    let selectedOrigin = payload.origin !== '' ? payload.origin : candidates[0];
    if (candidates.length > 1) {
      this.scanPending = true;
      try {
        selectedOrigin = await probeReachableOrigin(candidates);
      } finally {
        this.scanPending = false;
      }
      if (selectedOrigin === '') {
        throw new Error('未探测到可用的 WeClaw 服务，请检查网络后重试');
      }
    }
    if (payload.secret === '') {
      if (selectedOrigin !== activeOrigin) {
        throw new Error('该二维码缺少配对密钥，无法切换主机');
      }
      if (candidates.length > 1) {
        this.host.candidateStoreHandler(candidates, selectedOrigin);
      }
      const text = this.pairPayloadText(payload);
      if (text === '') {
        throw new Error('二维码内容无效');
      }
      return text;
    }
    if (selectedOrigin !== activeOrigin) {
      const plaintextNotice = isPlaintextHttp(selectedOrigin)
        ? ` ${selectedOrigin} 使用明文 HTTP，链路内容可能被同网段设备读取，请仅在可信网络中使用。`
        : '';
      const confirmed = await this.host.confirmHandler(
        '切换主机？',
        `二维码属于 ${selectedOrigin}。确认后原生壳会切换主机并重新加载页面，当前页面不会收到新主机的配对密钥。${plaintextNotice}`,
      );
      if (!confirmed) {
        throw new Error('已取消跨主机切换');
      }
    }
    this.scanPending = true;
    try {
      await this.host.switchHostHandler(
        selectedOrigin,
        payload.secret,
        candidates,
        selectedOrigin !== activeOrigin,
      );
    } finally {
      this.scanPending = false;
    }
    throw new Error('跨 Origin 扫码已由原生接管');
  }
}
