import { createHash, randomBytes } from 'node:crypto';
import { existsSync, readFileSync } from 'node:fs';
import { chmod, mkdir, readFile, rename, writeFile } from 'node:fs/promises';
import { dirname, join } from 'node:path';

export function loadOptionalEnvFile(dataDir = process.env.DATA_DIR || '/data') {
  const envPath = join(dataDir, '.env');
  if (!existsSync(envPath)) return false;
  // Node.js 22 native loader; does not override already-set process.env keys.
  process.loadEnvFile(envPath);
  return true;
}

export const APP_VERSION = (() => {
  try {
    return JSON.parse(readFileSync(new URL('../package.json', import.meta.url), 'utf8')).version || '0.5.0';
  } catch {
    return '0.5.0';
  }
})();

export function normalizeEmail(value) {
  const email = String(value ?? '').trim().toLowerCase();
  if (!/^[^\s@]+@[^\s@]+\.[^\s@]+$/.test(email) || email.length > 254) {
    throw new Error('Enter a valid full email address');
  }
  return email;
}

export function accountHash(email) {
  return createHash('sha256').update(normalizeEmail(email)).digest('hex').slice(0, 16);
}

export function loadConfig(env = process.env) {
  const dataDir = env.DATA_DIR || '/data';
  const mailcomEmail = normalizeEmail(env.MAILCOM_EMAIL);
  const outlookClientId = String(env.OUTLOOK_CLIENT_ID ?? '').trim();
  if (!outlookClientId || /^0+$/.test(outlookClientId.replaceAll('-', ''))) {
    throw new Error('OUTLOOK_CLIENT_ID is required');
  }
  const syncIntervalSec = Math.max(10, Number(env.SYNC_INTERVAL_SEC) || 15);
  const lookbackSec = Math.max(30, Number(env.LOOKBACK_SEC) || 120);
  const initialLookbackHours = Math.max(0, Number(env.INITIAL_LOOKBACK_HOURS ?? 24));
  const parseOptionalDaysMs = (raw) => {
    if (raw === undefined || String(raw).trim() === '') return null;
    const days = Number(raw);
    return Number.isFinite(days) && days >= 0 ? days * 86400 * 1000 : null;
  };
  const alertWebhookUrl = String(env.ALERT_WEBHOOK_URL ?? '').trim();
  if (alertWebhookUrl && !alertWebhookUrl.startsWith('https://') && !alertWebhookUrl.startsWith('http://')) {
    throw new Error('ALERT_WEBHOOK_URL must start with http:// or https://');
  }
  return {
    version: APP_VERSION,
    dataDir,
    mailcomSessionDir: join(dataDir, 'mailcom-session'),
    outlookSessionPath: join(dataDir, 'outlook-session.json'),
    statePath: join(dataDir, 'state.json'),
    mailcomEmail,
    outlookClientId,
    outlookFolderName: String(env.OUTLOOK_FOLDER_NAME || 'mailcom').trim() || 'mailcom',
    mailcomArchiveFolderName: String(env.MAILCOM_ARCHIVE_FOLDER_NAME || 'Archive').trim() || 'Archive',
    syncIntervalMs: syncIntervalSec * 1000,
    lookbackMs: lookbackSec * 1000,
    initialLookbackMs: initialLookbackHours * 3600 * 1000,
    folderLookbackMs: {
      sent: parseOptionalDaysMs(env.SENT_LOOKBACK_DAYS),
      archive: parseOptionalDaysMs(env.ARCHIVE_LOOKBACK_DAYS),
      spam: parseOptionalDaysMs(env.SPAM_LOOKBACK_DAYS),
      trash: parseOptionalDaysMs(env.TRASH_LOOKBACK_DAYS),
    },
    includeCustomFolders: env.INCLUDE_CUSTOM_FOLDERS === '1',
    trashOnOutlookHardDelete: env.TRASH_ON_OUTLOOK_HARD_DELETE !== '0',
    alertWebhookUrl,
  };
}

export async function readJsonFile(path, fallback = undefined) {
  try {
    return JSON.parse(await readFile(path, 'utf8'));
  } catch (error) {
    if (error.code === 'ENOENT') return fallback;
    throw error;
  }
}

export async function writeJsonAtomic(path, data) {
  const dir = dirname(path);
  await mkdir(dir, { recursive: true, mode: 0o700 });
  await chmod(dir, 0o700).catch(() => {});
  const temp = `${path}.${process.pid}.${randomBytes(6).toString('hex')}.tmp`;
  await writeFile(temp, `${JSON.stringify(data, null, 2)}\n`, { mode: 0o600, flag: 'wx' });
  await rename(temp, path);
  await chmod(path, 0o600);
}

export function logEvent(level, event, details = {}) {
  const line = JSON.stringify({ ts: new Date().toISOString(), level, event, ...details });
  if (level === 'error') console.error(line);
  else console.log(line);
}

export async function sendAlert(webhookUrl, title, message) {
  if (!webhookUrl) return;
  try {
    await fetch(webhookUrl, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ title, message, source: 'mailcom-outlook-sync', ts: new Date().toISOString() }),
      signal: AbortSignal.timeout(10_000),
    });
  } catch (error) {
    logEvent('error', 'alert-webhook-failed', { errorType: error?.name || 'Error' });
  }
}
