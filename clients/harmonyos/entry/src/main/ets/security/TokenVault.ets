import { asset } from '@kit.AssetStoreKit';
import { util } from '@kit.ArkTS';
import { sha256Hex } from '../model/HostConfig';

const ALIAS_PREFIX = 'weclaw.device-token.v1.';
const TOKEN_VERSION = 1;
const ASSET_NOT_FOUND = 24000002;

interface StoredToken {
  version: number;
  origin: string;
  deviceToken: string;
  updatedAt: number;
}

interface RawStoredToken {
  version?: number;
  origin?: string;
  deviceToken?: string;
  updatedAt?: number;
}

function aliasFor(origin: string): string {
  return `${ALIAS_PREFIX}${sha256Hex(origin)}`;
}

function encodeAlias(origin: string): Uint8Array {
  return new util.TextEncoder().encodeInto(aliasFor(origin));
}

function encodeSecret(origin: string, deviceToken: string): Uint8Array {
  const record: StoredToken = {
    version: TOKEN_VERSION,
    origin,
    deviceToken,
    updatedAt: Date.now(),
  };
  return new util.TextEncoder().encodeInto(JSON.stringify(record));
}

function decodeSecret(bytes: Uint8Array | undefined): StoredToken | null {
  if (!bytes || bytes.length === 0) {
    return null;
  }
  let text = '';
  try {
    text = new util.TextDecoder().decodeToString(bytes);
  } catch {
    return null;
  }
  let parsed: RawStoredToken;
  try {
    parsed = JSON.parse(text) as RawStoredToken;
  } catch {
    return null;
  }
  if (!parsed || parsed.version !== TOKEN_VERSION) {
    return null;
  }
  if (typeof parsed.origin !== 'string' || typeof parsed.deviceToken !== 'string') {
    return null;
  }
  if (parsed.deviceToken === '') {
    return null;
  }
  return {
    version: TOKEN_VERSION,
    origin: parsed.origin,
    deviceToken: parsed.deviceToken,
    updatedAt: typeof parsed.updatedAt === 'number' ? parsed.updatedAt : 0,
  };
}

function isNotFound(error: Object): boolean {
  const code = (error as BusinessError).code;
  return code === ASSET_NOT_FOUND;
}

function querySecret(origin: string): Uint8Array | null {
  const query: asset.AssetMap = new Map();
  query.set(asset.Tag.ALIAS, encodeAlias(origin));
  query.set(asset.Tag.RETURN_TYPE, asset.ReturnType.ALL);
  let results: Array<asset.AssetMap>;
  try {
    results = asset.querySync(query);
  } catch (error) {
    if (isNotFound(error)) {
      return null;
    }
    throw error as Error;
  }
  if (results.length === 0) {
    return null;
  }
  const secret = results[0].get(asset.Tag.SECRET);
  if (secret === undefined || typeof secret === 'boolean' || typeof secret === 'number') {
    return null;
  }
  return secret;
}

export class TokenVault {
  private mirror: Map<string, string> = new Map();

  loadToken(origin: string): string {
    if (origin === '') {
      return '';
    }
    const secret = querySecret(origin);
    const record = decodeSecret(secret === null ? undefined : secret);
    if (record === null || record.origin !== origin) {
      return '';
    }
    this.mirror.set(origin, record.deviceToken);
    return record.deviceToken;
  }

  hasToken(origin: string): boolean {
    if (origin === '') {
      return false;
    }
    if (this.mirror.has(origin)) {
      return true;
    }
    return this.loadToken(origin) !== '';
  }

  getToken(origin: string): string {
    const cached = this.mirror.get(origin);
    if (cached !== undefined) {
      return cached;
    }
    return this.loadToken(origin);
  }

  setToken(origin: string, deviceToken: string): void {
    const token = String(deviceToken || '').trim();
    if (origin === '' || token === '') {
      throw new Error('设备令牌无效');
    }
    const existing = querySecret(origin);
    const secret = encodeSecret(origin, token);
    try {
      if (existing === null) {
        const attributes: asset.AssetMap = new Map();
        attributes.set(asset.Tag.ALIAS, encodeAlias(origin));
        attributes.set(asset.Tag.SECRET, secret);
        attributes.set(asset.Tag.ACCESSIBILITY, asset.Accessibility.DEVICE_FIRST_UNLOCKED);
        asset.addSync(attributes);
      } else {
        const query: asset.AssetMap = new Map();
        query.set(asset.Tag.ALIAS, encodeAlias(origin));
        const update: asset.AssetMap = new Map();
        update.set(asset.Tag.SECRET, secret);
        asset.updateSync(query, update);
      }
    } catch {
      throw new Error('设备令牌写入失败');
    }
    this.mirror.set(origin, token);
  }

  clearToken(origin: string): void {
    this.mirror.delete(origin);
    if (origin === '') {
      return;
    }
    const query: asset.AssetMap = new Map();
    query.set(asset.Tag.ALIAS, encodeAlias(origin));
    try {
      asset.removeSync(query);
    } catch (error) {
      if (!isNotFound(error)) {
        throw error as Error;
      }
    }
  }
}
