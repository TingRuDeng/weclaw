import { AbilityConstant, common, UIAbility, Want } from '@kit.AbilityKit';
import { window } from '@kit.ArkUI';
import { BusinessError } from '@kit.BasicServicesKit';

const STATUS_BAR_LIGHT_BACKGROUND = '#FAF9F5';
const STATUS_BAR_DARK_BACKGROUND = '#191816';
const STATUS_BAR_LIGHT_CONTENT = '#191816';
const STATUS_BAR_DARK_CONTENT = '#FAF9F5';

export type StatusBarStyle = 'light' | 'dark';

export default class EntryAbility extends UIAbility {
  private mainWindow: window.Window | null = null;
  private foreground: boolean = true;

  onCreate(_want: Want, _launchParam: AbilityConstant.LaunchParam): void {
    AppContextHolder.set(this.context);
    EntryAbilityHolder.set(this);
  }

  onDestroy(): void {
    AppContextHolder.clear();
    EntryAbilityHolder.clear();
  }

  onWindowStageCreate(windowStage: window.WindowStage): void {
    try {
      const mainWindow = windowStage.getMainWindowSync();
      this.mainWindow = mainWindow;
      mainWindow.setWindowLayoutFullScreen(true);
    } catch {
      this.mainWindow = null;
    }
    this.applyStatusBarStyle('light');
    try {
      windowStage.loadContent('pages/Index');
    } catch {
      // 页面加载失败时保留启动窗口，由系统展示默认错误页。
    }
  }

  onWindowStageDestroy(): void {
    this.mainWindow = null;
  }

  onForeground(): void {
    this.foreground = true;
    EntryAbilityHolder.notifyForeground();
  }

  onBackground(): void {
    this.foreground = false;
  }

  isForeground(): boolean {
    return this.foreground;
  }

  updateStatusBarStyle(style: string): void {
    this.applyStatusBarStyle(style === 'dark' ? 'dark' : 'light');
  }

  private applyStatusBarStyle(style: StatusBarStyle): void {
    if (this.mainWindow === null) {
      return;
    }
    const dark = style === 'dark';
    this.mainWindow.setWindowSystemBarProperties({
      statusBarColor: dark ? STATUS_BAR_DARK_BACKGROUND : STATUS_BAR_LIGHT_BACKGROUND,
      statusBarContentColor: dark ? STATUS_BAR_DARK_CONTENT : STATUS_BAR_LIGHT_CONTENT,
      navigationBarColor: dark ? STATUS_BAR_DARK_BACKGROUND : STATUS_BAR_LIGHT_BACKGROUND,
      navigationBarContentColor: dark ? STATUS_BAR_DARK_CONTENT : STATUS_BAR_LIGHT_CONTENT,
    }).catch((_error: BusinessError) => {
      // 系统栏样式由宿主控制，失败时保留系统默认配色。
    });
  }
}

export class EntryAbilityHolder {
  private static ability: EntryAbility | null = null;
  private static foregroundListener: (() => void) | null = null;

  static set(ability: EntryAbility): void {
    EntryAbilityHolder.ability = ability;
  }

  static get(): EntryAbility | null {
    return EntryAbilityHolder.ability;
  }

  static setForegroundListener(listener: (() => void) | null): void {
    EntryAbilityHolder.foregroundListener = listener;
  }

  static notifyForeground(): void {
    const listener = EntryAbilityHolder.foregroundListener;
    if (listener === null) {
      return;
    }
    try {
      listener();
    } catch {
      // 页面恢复回调失败不得影响 Ability 生命周期。
    }
  }

  static clear(): void {
    EntryAbilityHolder.ability = null;
  }
}

export class AppContextHolder {
  private static abilityContext: common.UIAbilityContext | null = null;

  static set(context: common.UIAbilityContext): void {
    AppContextHolder.abilityContext = context;
  }

  static get(): common.UIAbilityContext | null {
    return AppContextHolder.abilityContext;
  }

  static clear(): void {
    AppContextHolder.abilityContext = null;
  }
}
