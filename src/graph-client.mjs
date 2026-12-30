import { readJsonFile, writeJsonAtomic } from './config.mjs';

const OAUTH_BASE = 'https://login.microsoftonline.com/consumers/oauth2/v2.0';
const GRAPH_BASE = 'https://graph.microsoft.com/v1.0';
const GRAPH_SCOPES = 'offline_access Mail.ReadWrite User.Read';

// Custom MAPI single-value extended properties
const PROP_MESSAGE_FLAGS = 'Integer 0x0E07';
const PROP_DELIVERY_TIME = 'SystemTime 0x0E06';
const PROP_MAILCOM_ID = 'String {a1b2c3d4-e5f6-4a7b-8c9d-0e1f2a3b4c5d} Name mailcom_id';

export function parseAddressEntry(raw) {
  const text = String(raw ?? '').trim();
  if (!text) return null;
  const angle = text.match(/^(?:"?([^"]*)"?\s*)?<([^<>\s@]+@[^<>\s@]+)>$/);
  if (angle) {
    const name = angle[1]?.trim();
    const address = angle[2].trim();
    return { emailAddress: name ? { name, address } : { address } };
  }
  const plain = text.match(/([^\s<>]+@[^\s<>]+)/);
  if (plain) return { emailAddress: { address: plain[1].trim() } };
  return null;
}

export function parseAddressList(value) {
  const list = Array.isArray(value) ? value : value ? [value] : [];
  return list.map(parseAddressEntry).filter(Boolean);
}

export async function requestDeviceCode({ clientId, fetchImpl = fetch }) {
  const res = await fetchImpl(`${OAUTH_BASE}/devicecode`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
    body: new URLSearchParams({ client_id: clientId, scope: GRAPH_SCOPES }),
  });
  const body = await res.json().catch(() => ({}));
  if (!res.ok || !body.device_code) {
    throw new Error(`Outlook device code request failed (HTTP ${res.status}): ${body.error_description || body.error || 'unknown'}`);
  }
  return body;
}

export async function pollDeviceToken({ clientId, deviceCode, intervalSec = 5, expiresIn = 900, fetchImpl = fetch }) {
  const deadline = Date.now() + expiresIn * 1000;
  let waitMs = Math.max(2, Number(intervalSec) || 5) * 1000;
  while (Date.now() < deadline) {
    await new Promise((resolve) => setTimeout(resolve, waitMs));
    const res = await fetchImpl(`${OAUTH_BASE}/token`, {
      method: 'POST',
      headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
      body: new URLSearchParams({
        grant_type: 'urn:ietf:params:oauth:grant-type:device_code',
        client_id: clientId,
        device_code: deviceCode,
      }),
    });
    const body = await res.json().catch(() => ({}));
    if (res.ok && body.access_token && body.refresh_token) {
      return {
        accessToken: body.access_token,
        refreshToken: body.refresh_token,
        expiresAt: Date.now() + (Number(body.expires_in) || 3600) * 1000,
        scope: body.scope || GRAPH_SCOPES,
        updatedAt: Date.now(),
      };
    }
    if (body.error === 'authorization_pending') continue;
    if (body.error === 'slow_down') { waitMs += 5000; continue; }
    throw new Error(`Outlook authorization failed: ${body.error_description || body.error || `HTTP ${res.status}`}`);
  }
  throw new Error('Outlook device code authorization timed out');
}

export class GraphClient {
  constructor({ clientId, sessionPath, fetchImpl = fetch }) {
    this.clientId = clientId;
    this.sessionPath = sessionPath;
    this.fetchImpl = fetchImpl;
    this.session = null;
    this.refreshPromise = null;
  }

  async loadSession() {
    this.session = await readJsonFile(this.sessionPath);
    if (!this.session?.refreshToken) {
      throw new Error('Outlook session not found; run setup-outlook first');
    }
    return this.session;
  }

  async refreshToken() {
    if (this.refreshPromise) return this.refreshPromise;
    this.refreshPromise = (async () => {
      if (!this.session?.refreshToken) await this.loadSession();
      const res = await this.fetchImpl(`${OAUTH_BASE}/token`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
        body: new URLSearchParams({
          client_id: this.clientId,
          grant_type: 'refresh_token',
          refresh_token: this.session.refreshToken,
          scope: GRAPH_SCOPES,
        }),
      });
      const body = await res.json().catch(() => ({}));
      if (!res.ok || !body.access_token) {
        const err = new Error(`Outlook token refresh failed (HTTP ${res.status}): ${body.error || 'unknown'}`);
        err.status = res.status;
        throw err;
      }
      this.session = {
        accessToken: body.access_token,
        refreshToken: body.refresh_token || this.session.refreshToken,
        expiresAt: Date.now() + (Number(body.expires_in) || 3600) * 1000,
        scope: body.scope || this.session.scope || GRAPH_SCOPES,
        updatedAt: Date.now(),
      };
      await writeJsonAtomic(this.sessionPath, this.session);
      return this.session;
    })();
    try {
      return await this.refreshPromise;
    } finally {
      this.refreshPromise = null;
    }
  }

  async ensureAccessToken() {
    if (!this.session) await this.loadSession();
    if (!this.session.accessToken || Date.now() > (this.session.expiresAt || 0) - 120_000) {
      await this.refreshToken();
    }
    return this.session.accessToken;
  }

  async request(path, { method = 'GET', json, allow404 = false, retryAuth = true } = {}) {
    const token = await this.ensureAccessToken();
    const url = path.startsWith('https://') ? path : `${GRAPH_BASE}${path}`;
    const headers = { Authorization: `Bearer ${token}` };
    let body;
    if (json !== undefined) {
      headers['Content-Type'] = 'application/json';
      body = JSON.stringify(json);
    }
    const res = await this.fetchImpl(url, { method, headers, body, signal: AbortSignal.timeout(30_000) });
    if (res.status === 401 && retryAuth) {
      await this.refreshToken();
      return this.request(path, { method, json, allow404, retryAuth: false });
    }
    if (allow404 && res.status === 404) return null;
    if (res.status === 204) return null;
    const text = await res.text();
    const data = text ? JSON.parse(text) : null;
    if (!res.ok) {
      const err = new Error(`Graph ${method} ${path} failed (HTTP ${res.status}): ${data?.error?.code || 'unknown'}`);
      err.status = res.status;
      throw err;
    }
    return data;
  }

  async getWellKnownFolderId(name) {
    const folder = await this.request(`/me/mailFolders/${encodeURIComponent(name)}?$select=id,displayName`);
    return folder.id;
  }

  async ensureFolder(displayName) {
    const encodedName = displayName.replaceAll("'", "''");
    const list = await this.request(`/me/mailFolders?$filter=displayName eq '${encodeURIComponent(encodedName)}'&$select=id,displayName`);
    if (list?.value?.length) return list.value[0].id;
    const created = await this.request('/me/mailFolders', {
      method: 'POST',
      json: { displayName },
    });
    return created.id;
  }

  async ensureChildFolder(parentFolderId, displayName) {
    const encodedName = displayName.replaceAll("'", "''");
    const list = await this.request(
      `/me/mailFolders/${encodeURIComponent(parentFolderId)}/childFolders?$filter=displayName eq '${encodeURIComponent(encodedName)}'&$select=id,displayName`,
    );
    if (list?.value?.length) return list.value[0].id;
    const created = await this.request(
      `/me/mailFolders/${encodeURIComponent(parentFolderId)}/childFolders`,
      { method: 'POST', json: { displayName } },
    );
    return created.id;
  }

  async ensureStandardFolders(targetFolderName) {
    const [targetId, deletedId, archiveId] = await Promise.all([
      this.ensureFolder(targetFolderName),
      this.getWellKnownFolderId('deleteditems'),
      this.getWellKnownFolderId('archive'),
    ]);
    const [inboxChildId, sentChildId, draftsChildId, outboxChildId, spamId, archiveChildId, trashChildId] = await Promise.all([
      this.ensureChildFolder(targetId, 'Inbox'),
      this.ensureChildFolder(targetId, 'Sent'),
      this.ensureChildFolder(targetId, 'Drafts'),
      this.ensureChildFolder(targetId, 'Outbox'),
      this.ensureChildFolder(targetId, 'Spam'),
      this.ensureChildFolder(targetId, 'Archive'),
      this.ensureChildFolder(targetId, 'Trash'),
    ]);
    return { targetId, inboxChildId, sentChildId, draftsChildId, outboxChildId, spamId, archiveChildId, trashChildId, deletedId, archiveId };
  }

  async listOutboxMessages(folderId) {
    const res = await this.request(
      `/me/mailFolders/${encodeURIComponent(folderId)}/messages?$top=20&$select=id,subject,body,from,toRecipients,ccRecipients,bccRecipients,hasAttachments,isDraft`,
    );
    return res?.value || [];
  }

  async listMessageAttachments(messageId) {
    const res = await this.request(
      `/me/messages/${encodeURIComponent(messageId)}/attachments?$select=name,contentType,contentBytes,size`,
    );
    return res?.value || [];
  }

  async moveMessage(messageId, destinationFolderId) {
    return this.request(`/me/messages/${encodeURIComponent(messageId)}/move`, {
      method: 'POST',
      json: { destinationId: destinationFolderId },
      allow404: true,
    });
  }

  async deleteMessage(messageId) {
    return this.request(`/me/messages/${encodeURIComponent(messageId)}`, {
      method: 'DELETE',
      allow404: true,
    });
  }

  async createReceivedMessage({ folderId, mailcomId, from, to, cc, subject, htmlBody, receivedAtMs, isRead = false }) {
    const fromEntries = parseAddressList(from);
    const receivedIso = new Date(Number.isFinite(receivedAtMs) && receivedAtMs > 0 ? receivedAtMs : Date.now()).toISOString();
    const payload = {
      subject: String(subject || ''),
      body: { contentType: 'HTML', content: String(htmlBody || '') },
      isRead: Boolean(isRead),
      toRecipients: parseAddressList(to),
      ccRecipients: parseAddressList(cc),
      singleValueExtendedProperties: [
        // 0 = unread received message (non-draft), 1 = read received message (non-draft)
        { id: PROP_MESSAGE_FLAGS, value: isRead ? '1' : '0' },
        { id: PROP_DELIVERY_TIME, value: receivedIso },
        { id: PROP_MAILCOM_ID, value: String(mailcomId) },
      ],
    };
    if (fromEntries.length) {
      payload.from = fromEntries[0];
      payload.sender = fromEntries[0];
    }
    return this.request(`/me/mailFolders/${encodeURIComponent(folderId)}/messages`, {
      method: 'POST',
      json: payload,
    });
  }

  async addFileAttachment(messageId, { name, contentType, contentBytes }) {
    return this.request(`/me/messages/${encodeURIComponent(messageId)}/attachments`, {
      method: 'POST',
      json: {
        '@odata.type': '#microsoft.graph.fileAttachment',
        name: name || 'attachment',
        contentType: contentType || 'application/octet-stream',
        contentBytes,
      },
    });
  }

  async setRead(messageId, isRead) {
    return this.request(`/me/messages/${encodeURIComponent(messageId)}`, {
      method: 'PATCH',
      json: { isRead: Boolean(isRead) },
      allow404: true,
    });
  }

  async scanTaggedMessagesByFolders(folderIds, top = 100) {
    const validIds = [...new Set((folderIds || []).filter(Boolean))];
    const byMailcomId = new Map();
    const filterExpr = `id eq '${PROP_MAILCOM_ID}'`;
    const chunkSize = 20;
    for (let i = 0; i < validIds.length; i += chunkSize) {
      const chunk = validIds.slice(i, i + chunkSize);
      const requests = chunk.map((folderId, idx) => ({
        id: String(idx),
        method: 'GET',
        url: `/me/mailFolders/${encodeURIComponent(folderId)}/messages?$top=${top}&$select=id,parentFolderId,isRead&$expand=singleValueExtendedProperties($filter=${encodeURIComponent(filterExpr)})`,
      }));
      const res = await this.request('/$batch', { method: 'POST', json: { requests } });
      for (const item of res?.responses || []) {
        if (!item || item.status < 200 || item.status >= 300) continue;
        for (const msg of item.body?.value || []) {
          const mailcomId = msg?.singleValueExtendedProperties?.[0]?.value;
          if (!mailcomId || !msg?.id) continue;
          byMailcomId.set(String(mailcomId), {
            status: 200,
            outlookId: msg.id,
            parentFolderId: msg.parentFolderId,
            isRead: Boolean(msg.isRead),
          });
        }
      }
    }
    return byMailcomId;
  }

  async batchGetMessageStates(outlookIds) {
    const results = new Map();
    const chunkSize = 20;
    for (let i = 0; i < outlookIds.length; i += chunkSize) {
      const chunk = outlookIds.slice(i, i + chunkSize);
      const requests = chunk.map((id, idx) => ({
        id: String(idx),
        method: 'GET',
        url: `/me/messages/${encodeURIComponent(id)}?$select=id,parentFolderId,isRead`,
      }));
      const res = await this.request('/$batch', { method: 'POST', json: { requests } });
      for (const item of res?.responses || []) {
        const outlookId = chunk[Number(item.id)];
        if (!outlookId) continue;
        if (item.status === 404) {
          results.set(outlookId, { status: 404 });
        } else if (item.status >= 200 && item.status < 300 && item.body) {
          results.set(outlookId, {
            status: item.status,
            parentFolderId: item.body.parentFolderId,
            isRead: Boolean(item.body.isRead),
          });
        }
      }
    }
    return results;
  }
}
