import { MailComClient } from 'maildotcom-sdk';
import { loadConfig, loadOptionalEnvFile, logEvent, sendAlert } from './config.mjs';
import { installIpv4DnsCache } from './dns-ipv4.mjs';
import { GraphClient } from './graph-client.mjs';
import { createSdkFetch } from './sdk-fetch.mjs';
import { StateStore } from './state-store.mjs';
import { SyncEngine } from './sync-engine.mjs';

installIpv4DnsCache();

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

async function main() {
  process.umask(0o077);
  if (loadOptionalEnvFile()) {
    logEvent('info', 'env-file-loaded', { path: `${process.env.DATA_DIR || '/data'}/.env` });
  }
  const config = loadConfig();
  const mailcom = new MailComClient({
    email: config.mailcomEmail,
    sessionDir: config.mailcomSessionDir,
    fetch: createSdkFetch(),
  });
  const graph = new GraphClient({
    clientId: config.outlookClientId,
    sessionPath: config.outlookSessionPath,
  });
  const stateStore = new StateStore(config.statePath);
  const engine = new SyncEngine({ config, mailcom, graph, stateStore });

  let stopping = false;
  const onStop = (signal) => {
    logEvent('info', 'shutdown-requested', { signal });
    stopping = true;
  };
  process.on('SIGINT', () => onStop('SIGINT'));
  process.on('SIGTERM', () => onStop('SIGTERM'));

  await engine.init();

  let consecutiveFailures = 0;
  let alerted = false;
  let lastFolderRefresh = Date.now();

  while (!stopping) {
    try {
      if (config.includeCustomFolders && Date.now() - lastFolderRefresh > 300_000) {
        await engine.refreshMailcomFolders();
        lastFolderRefresh = Date.now();
      }
      await engine.runCycle();
      if (alerted) {
        await sendAlert(config.alertWebhookUrl, 'mailcom-outlook-sync 恢复', '双向同步已恢复正常。');
        alerted = false;
      }
      consecutiveFailures = 0;
    } catch (error) {
      consecutiveFailures += 1;
      const status = error?.status;
      logEvent('error', 'sync-cycle-failed', {
        consecutiveFailures,
        errorType: error?.name || 'Error',
        status,
      });
      if ((consecutiveFailures >= 3 || status === 401 || status === 403) && !alerted) {
        await sendAlert(
          config.alertWebhookUrl,
          'mailcom-outlook-sync 异常',
          `同步连续失败 ${consecutiveFailures} 次（status=${status ?? 'none'}），请检查容器日志或重新授权 OAuth。`,
        );
        alerted = true;
      }
    }

    const jitter = Math.floor(Math.random() * 4000) - 2000;
    const backoff = consecutiveFailures > 0
      ? Math.min(300_000, config.syncIntervalMs * (2 ** Math.min(consecutiveFailures, 4)))
      : config.syncIntervalMs;
    await sleep(Math.max(10_000, backoff + jitter));
  }

  await stateStore.save();
  logEvent('info', 'shutdown-complete');
}

main().catch((error) => {
  logEvent('error', 'fatal-startup-error', { errorType: error?.name || 'Error', message: error?.message });
  process.exitCode = 1;
});
