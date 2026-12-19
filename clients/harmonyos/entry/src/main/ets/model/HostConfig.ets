import { preferences } from '@kit.ArkData';
import { common } from '@kit.AbilityKit';
import { url, util } from '@kit.ArkTS';
import { cryptoFramework } from '@kit.CryptoArchitectureKit';

const STORE_NAME = 'weclaw.hosts.v1';
const STORE_KEY = 'hosts';
const STORE_VERSION = 1;

export interface PairPayload {
  origin: string;
  secret: string;
  pairId: string;
  code: string;
  origins: string[];
}

export interface HostEntry {
  origin: string;
  displayName: string;
  lastUsedAt: number;
}

export interface HostState {
  version: number;
  currentOrigin: string;
  hosts: HostEntry[];
}

interface RawHostEntry {
  origin?: string;
  displayName?: string;
  lastUsedAt?: number;
}

interface RawHostState {
  version?: number;
  currentOrigin?: string;
  hosts?: RawHostEntry[];
}

export function emptyHostState(): HostState {
  return { version: STORE_VERSION, currentOrigin: '', hosts: [] };
}

function isWildcardHost(hostname: string): boolean {
  return hostname === '' || hostname.includes('*');
}

export function normalizeCanonicalOrigin(raw: string): string {
  const text = String(raw || '').trim();
  const lowered = text.toLowerCase();
  if (text === '' || text.includes('*')) {
    return '';
  }
  if (!lowered.startsWith('http://') && !lowered.startsWith('https://')) {
    return '';
  }
  let parsed: url.URL;
  try {
    parsed = url.URL.parseURL(text);
  } catch {
    return '';
  }
  const protocol = parsed.protocol.toLowerCase();
  if (protocol !== 'http:' && protocol !== 'https:') {
    return '';
  }
  if (parsed.username !== '' || parsed.password !== '') {
    return '';
  }
  if (parsed.search !== '' || parsed.hash !== '') {
    return '';
  }
  if (parsed.pathname !== '/' && parsed.pathname !== '') {
    return '';
  }
  const hostname = parsed.hostname.toLowerCase();
  if (isWildcardHost(hostname)) {
    return '';
  }
  const port = parsed.port;
  const defaultPort = protocol === 'https:' ? '443' : '80';
  const suffix = port === '' || port === defaultPort ? '' : `:${port}`;
  return `${protocol}//${hostname}${suffix}`;
}

function parsePairParams(raw: string): PairPayload | null {
  const text = String(raw || '').trim();
  if (text === '') {
    return null;
  }
  let search = '';
  const hashIndex = text.indexOf('#');
  if (hashIndex !== -1) {
    search = text.slice(hashIndex + 1);
  } else {
    const queryIndex = text.indexOf('?');
    if (queryIndex !== -1) {
      search = text.slice(queryIndex + 1);
    }
  }
  if (search === '') {
    return null;
  }
  let params: url.URLParams;
  try {
    params = new url.URLParams(search);
  } catch {
    return null;
  }
  const secret = String(params.get('pair') || '').trim();
  const pairId = String(params.get('pairId') || params.get('pair_id') || '').trim();
  if (secret === '' && pairId === '') {
    return null;
  }
  let origin = '';
  if (hashIndex !== -1) {
    origin = normalizeCanonicalOrigin(text.slice(0, hashIndex));
  } else {
    const queryIndex = text.indexOf('?');
    origin = normalizeCanonicalOrigin(queryIndex === -1 ? text : text.slice(0, queryIndex));
  }
  if (origin === '') {
    return null;
  }
  const origins: string[] = [];
  const appendOrigin = (value: string): void => {
    const normalized = normalizeCanonicalOrigin(value);
    if (normalized === '') {
      return;
    }
    const key = normalized.toLowerCase();
    if (origins.some((candidate) => candidate.toLowerCase() === key)) {
      return;
    }
    origins.push(normalized);
  };
  appendOrigin(origin);
  const rawOrigins = String(params.get('origins') || '');
  if (rawOrigins !== '') {
    for (const item of rawOrigins.split(',')) {
      appendOrigin(item);
    }
  }
  return { origin, secret, pairId, code: '', origins };
}

export function parsePairPayload(raw: string): PairPayload | null {
  const text = String(raw || '').trim();
  if (text === '') {
    return null;
  }
  const lowered = text.toLowerCase();
  if (lowered.startsWith('http://') || lowered.startsWith('https://')) {
    return parsePairParams(text);
  }
  if (/^\d{8}$/.test(text)) {
    return { origin: '', secret: '', pairId: '', code: text, origins: [] };
  }
  if (/^[A-Za-z0-9_-]{16,}$/.test(text)) {
    return { origin: '', secret: text, pairId: '', code: '', origins: [] };
  }
  return null;
}

export function isPlaintextHttp(origin: string): boolean {
  return String(origin || '').toLowerCase().startsWith('http://');
}

export function originOfUrl(raw: string): string {
  const text = String(raw || '').trim();
  const lowered = text.toLowerCase();
  if (text === '' || text.includes('*')) {
    return '';
  }
  if (!lowered.startsWith('http://') && !lowered.startsWith('https://')) {
    return '';
  }
  let parsed: url.URL;
  try {
    parsed = url.URL.parseURL(text);
  } catch {
    return '';
  }
  const protocol = parsed.protocol.toLowerCase();
  if (protocol !== 'http:' && protocol !== 'https:') {
    return '';
  }
  if (parsed.username !== '' || parsed.password !== '') {
    return '';
  }
  const hostname = parsed.hostname.toLowerCase();
  if (isWildcardHost(hostname)) {
    return '';
  }
  const defaultPort = protocol === 'https:' ? '443' : '80';
  const suffix = parsed.port === '' || parsed.port === defaultPort ? '' : `:${parsed.port}`;
  return `${protocol}//${hostname}${suffix}`;
}

function copyHost(host: HostEntry): HostEntry {
  return { origin: host.origin, displayName: host.displayName, lastUsedAt: host.lastUsedAt };
}

function toHostEntry(raw: RawHostEntry): HostEntry | null {
  if (!raw || typeof raw !== 'object') {
    return null;
  }
  const origin = normalizeCanonicalOrigin(String(raw.origin || ''));
  if (origin === '') {
    return null;
  }
  const displayName = typeof raw.displayName === 'string' ? raw.displayName.trim() : '';
  const lastUsedAt = typeof raw.lastUsedAt === 'number' && Number.isFinite(raw.lastUsedAt) ? raw.lastUsedAt : 0;
  return { origin, displayName, lastUsedAt };
}

function parseHostState(raw: string): HostState | null {
  if (raw === '') {
    return emptyHostState();
  }
  let parsed: RawHostState;
  try {
    parsed = JSON.parse(raw) as RawHostState;
  } catch {
    return null;
  }
  if (!parsed || typeof parsed !== 'object' || parsed.version !== STORE_VERSION) {
    return null;
  }
  const hosts: HostEntry[] = [];
  const list = Array.isArray(parsed.hosts) ? parsed.hosts : [];
  for (const item of list) {
    const entry = toHostEntry(item);
    if (entry && !hosts.some((host) => host.origin === entry.origin)) {
      hosts.push(entry);
    }
  }
  const currentOrigin = normalizeCanonicalOrigin(String(parsed.currentOrigin || ''));
  const validCurrent = hosts.some((host) => host.origin === currentOrigin) ? currentOrigin : '';
  return { version: STORE_VERSION, currentOrigin: validCurrent, hosts };
}

export class HostStore {
  private store: preferences.Preferences;
  private state: HostState = emptyHostState();
  private available = true;
  private corrupt = false;

  constructor(context: common.Context) {
    this.store = preferences.getPreferencesSync(context, { name: STORE_NAME });
    this.load();
  }

  private load(): void {
    let raw = '';
    try {
      const value = this.store.getSync(STORE_KEY, '');
      raw = typeof value === 'string' ? value : '';
    } catch {
      this.available = false;
      this.state = emptyHostState();
      return;
    }
    const parsed = parseHostState(raw);
    if (parsed === null) {
      this.corrupt = true;
      this.state = emptyHostState();
      return;
    }
    this.state = parsed;
  }

  private persist(next: HostState): void {
    const payload = JSON.stringify(next);
    try {
      this.store.putSync(STORE_KEY, payload);
      this.store.flushSync();
    } catch {
      this.available = false;
      throw new Error('主机配置写入失败');
    }
    this.state = next;
    this.corrupt = false;
  }

  getState(): HostState {
    return {
      version: this.state.version,
      currentOrigin: this.state.currentOrigin,
      hosts: this.state.hosts.map((host) => copyHost(host)),
    };
  }

  currentOrigin(): string {
    return this.state.currentOrigin;
  }

  hosts(): HostEntry[] {
    return this.state.hosts.map((host) => copyHost(host));
  }

  isCorrupt(): boolean {
    return this.corrupt;
  }

  isAvailable(): boolean {
    return this.available;
  }

  hasHost(origin: string): boolean {
    const normalized = normalizeCanonicalOrigin(origin);
    return normalized !== '' && this.state.hosts.some((host) => host.origin === normalized);
  }

  addHost(origin: string, displayName: string): HostEntry {
    const normalized = normalizeCanonicalOrigin(origin);
    if (normalized === '') {
      throw new Error('主机地址无效');
    }
    const name = String(displayName || '').trim();
    const now = Date.now();
    const hosts = this.state.hosts.map((host) => copyHost(host));
    const existing = hosts.find((host) => host.origin === normalized);
    if (existing) {
      existing.displayName = name !== '' ? name : existing.displayName;
      existing.lastUsedAt = now;
    } else {
      hosts.push({ origin: normalized, displayName: name, lastUsedAt: now });
    }
    this.persist({ version: STORE_VERSION, currentOrigin: normalized, hosts });
    return { origin: normalized, displayName: name, lastUsedAt: now };
  }

  // addCandidateHosts 批量保存扫码候选地址；保留已有自定义备注名，仅选中地址更新最近使用时间。
  addCandidateHosts(origins: string[], selectedOrigin: string): void {
    const selected = normalizeCanonicalOrigin(selectedOrigin);
    if (selected === '') {
      throw new Error('主机地址无效');
    }
    const ordered: string[] = [selected];
    for (const raw of origins) {
      const normalized = normalizeCanonicalOrigin(raw);
      if (normalized !== '' && !ordered.includes(normalized)) {
        ordered.push(normalized);
      }
    }
    const now = Date.now();
    const hosts = this.state.hosts.map((host) => copyHost(host));
    for (const origin of ordered) {
      const existing = hosts.find((host) => host.origin === origin);
      if (existing) {
        if (origin === selected) {
          existing.lastUsedAt = now;
        }
      } else {
        hosts.push({ origin, displayName: '', lastUsedAt: origin === selected ? now : 0 });
      }
    }
    this.persist({ version: STORE_VERSION, currentOrigin: selected, hosts });
  }

  setCurrent(origin: string): void {
    const normalized = normalizeCanonicalOrigin(origin);
    if (normalized === '' || !this.hasHost(normalized)) {
      throw new Error('主机未保存');
    }
    const now = Date.now();
    const hosts = this.state.hosts.map((host) => {
      const copy = copyHost(host);
      if (copy.origin === normalized) {
        copy.lastUsedAt = now;
      }
      return copy;
    });
    this.persist({ version: STORE_VERSION, currentOrigin: normalized, hosts });
  }

  removeHost(origin: string): void {
    const normalized = normalizeCanonicalOrigin(origin);
    if (normalized === '' || !this.hasHost(normalized)) {
      return;
    }
    const hosts = this.state.hosts.filter((host) => host.origin !== normalized).map((host) => copyHost(host));
    const currentOrigin = this.state.currentOrigin === normalized ? (hosts.length > 0 ? hosts[0].origin : '') : this.state.currentOrigin;
    this.persist({ version: STORE_VERSION, currentOrigin, hosts });
  }
}

export function sha256Hex(input: string): string {
  try {
    const md = cryptoFramework.createMd('SHA256');
    const encoder = new util.TextEncoder();
    md.updateSync({ data: encoder.encodeInto(input) });
    const bytes = md.digestSync().data;
    let output = '';
    for (const byte of bytes) {
      output += byte.toString(16).padStart(2, '0');
    }
    return output;
  } catch {
    throw new Error('Origin 摘要计算失败');
  }
}
