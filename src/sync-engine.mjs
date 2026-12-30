import { normalizeMailId } from 'maildotcom-sdk';
import { logEvent } from './config.mjs';

const MAX_SIMPLE_ATTACHMENT_BYTES = 3 * 1024 * 1024;
const EXCLUDED_FOLDER_TYPES = new Set(['TRASH', 'DRAFTS', 'OUTBOX', 'SENT', 'SPAM']);

const flattenFolders = (items = []) => items.flatMap((f) => [f, ...flattenFolders(f.folders || [])]);
const mailIdOf = (msg) => msg?.attribute?.mailIdentifier || (msg?.mailURI ? normalizeMailId(msg.mailURI) : '');
const internalDateOf = (msg) => {
  const n = Number(msg?.attribute?.internalDate ?? msg?.mailHeader?.date);
  return Number.isFinite(n) && n > 0 ? n : 0;
};

export function assertBatchSuccess(result, mailId) {
  const entries = Object.entries(result || {});
  if (entries.length !== 1 || normalizeMailId(entries[0][0]) !== mailId) {
    throw new Error('mail.com action response did not match target message');
  }
  const status = entries[0][1]?.status;
  if (!Number.isInteger(status) || status < 200 || status >= 300) {
    throw new Error(`mail.com action rejected (status ${status})`);
  }
}

export class SyncEngine {
  constructor({ config, mailcom, graph, stateStore }) {
    this.config = config;
    this.mailcom = mailcom;
    this.graph = graph;
    this.stateStore = stateStore;
    this.folders = null;
    this.mailcomArchiveFolderId = null;
    this.mailcomInboxFolderId = null;
    this.mailcomSentFolderId = null;
    this.mailcomSpamFolderId = null;
    this.mailcomTrashFolderId = null;
    this.monitoredSources = [];
    this.failedOutboxIds = new Set();
  }

  async init() {
    await this.stateStore.load();
    await this.mailcom.auth.login();
    this.folders = await this.graph.ensureStandardFolders(this.config.outlookFolderName);
    this.stateStore.setFolderIds(this.folders);
    await this.refreshMailcomFolders();
    if (!this.stateStore.getLastPollAt()) {
      const startFrom = this.config.initialLookbackMs > 0
        ? Date.now() - this.config.initialLookbackMs
        : 0;
      this.stateStore.setLastPollAt(startFrom);
    }
    if (this.config.folderLookbackMs && typeof this.stateStore.setLastPollAtForKind === 'function') {
      for (const [kind, ms] of Object.entries(this.config.folderLookbackMs)) {
        if (ms !== null && ms !== undefined) {
          const overrideCutoff = ms === 0 ? 0 : Math.max(0, Date.now() - ms);
          this.stateStore.state.lastPollByKind[kind] = overrideCutoff;
        }
      }
    }
    await this.stateStore.save();
    logEvent('info', 'sync-initialized', {
      version: this.config.version || '0.5.0',
      outlookFolder: this.config.outlookFolderName,
      outlookSubfolders: ['Inbox', 'Sent', 'Drafts', 'Outbox', 'Spam', 'Archive', 'Trash'],
      mailcomArchiveFolder: this.config.mailcomArchiveFolderName,
      monitoredFolders: this.monitoredSources.length,
    });
  }

  async refreshMailcomFolders() {
    const rawFolders = flattenFolders(await this.mailcom.folders.list()).filter((f) => f.folderIdentifier);
    const inbox = rawFolders.find((f) => f.attribute?.folderType?.toUpperCase() === 'INBOX');
    if (!inbox) throw new Error('mail.com INBOX folder not found');
    this.mailcomInboxFolderId = inbox.folderIdentifier;

    const sent = rawFolders.find((f) => f.attribute?.folderType?.toUpperCase() === 'SENT');
    this.mailcomSentFolderId = sent?.folderIdentifier || null;

    const spam = rawFolders.find((f) => f.attribute?.folderType?.toUpperCase() === 'SPAM');
    this.mailcomSpamFolderId = spam?.folderIdentifier || null;

    const trash = rawFolders.find((f) => f.attribute?.folderType?.toUpperCase() === 'TRASH');
    this.mailcomTrashFolderId = trash?.folderIdentifier || null;

    let archive = rawFolders.find((f) => {
      const name = String(f.attribute?.folderName || f.attribute?.folderFullname || '').trim().toLowerCase();
      return name === this.config.mailcomArchiveFolderName.toLowerCase();
    });
    if (!archive) {
      archive = await this.mailcom.folders.create({ name: this.config.mailcomArchiveFolderName });
      logEvent('info', 'mailcom-archive-created', { name: this.config.mailcomArchiveFolderName });
    }
    this.mailcomArchiveFolderId = archive.folderIdentifier;

    const inboxTargetId = this.folders.inboxChildId || this.folders.targetId;
    const sources = [
      { folderId: this.mailcomInboxFolderId, kind: 'inbox', outlookFolderId: inboxTargetId },
    ];
    if (this.mailcomSentFolderId && this.folders.sentChildId) {
      sources.push({ folderId: this.mailcomSentFolderId, kind: 'sent', outlookFolderId: this.folders.sentChildId });
    }
    if (this.mailcomSpamFolderId && this.folders.spamId) {
      sources.push({ folderId: this.mailcomSpamFolderId, kind: 'spam', outlookFolderId: this.folders.spamId });
    }
    if (this.mailcomArchiveFolderId && this.folders.archiveChildId) {
      sources.push({ folderId: this.mailcomArchiveFolderId, kind: 'archive', outlookFolderId: this.folders.archiveChildId });
    }
    if (this.mailcomTrashFolderId && this.folders.trashChildId) {
      sources.push({ folderId: this.mailcomTrashFolderId, kind: 'trash', outlookFolderId: this.folders.trashChildId });
    }
    if (this.config.includeCustomFolders) {
      for (const f of rawFolders) {
        const type = f.attribute?.folderType?.toUpperCase() || '';
        if (f.folderIdentifier === this.mailcomInboxFolderId) continue;
        if (f.folderIdentifier === this.mailcomSentFolderId) continue;
        if (f.folderIdentifier === this.mailcomArchiveFolderId) continue;
        if (f.folderIdentifier === this.mailcomSpamFolderId) continue;
        if (f.folderIdentifier === this.mailcomTrashFolderId) continue;
        if (EXCLUDED_FOLDER_TYPES.has(type)) continue;
        sources.push({ folderId: f.folderIdentifier, kind: 'inbox', outlookFolderId: inboxTargetId });
      }
    }
    this.monitoredSources = sources;
  }

  async runCycle() {
    let dirty = false;

    // 0. Process explicit Outbox send queue (moved from Drafts -> Outbox)
    await this.processOutbox();

    // 1. Pull Outlook -> mail.com changes first (deletes, archives, spam moves, read flags)
    const outlookChangedIds = new Set();
    dirty = (await this.syncFromOutlook(outlookChangedIds)) || dirty;

    // 2. Pull mail.com -> Outlook (new messages + reverse read state)
    dirty = (await this.syncFromMailcom(outlookChangedIds)) || dirty;

    if (dirty) await this.stateStore.save();
  }

  async processOutbox() {
    if (!this.folders?.outboxChildId || typeof this.graph.listOutboxMessages !== 'function') return;
    if (typeof this.mailcom?.mail?.send !== 'function') return;
    const messages = await this.graph.listOutboxMessages(this.folders.outboxChildId);
    if (!messages.length) return;

    const extractEmails = (list) => (list || [])
      .map((item) => item?.emailAddress?.address?.trim())
      .filter(Boolean);
    const escapeHtml = (text) => String(text || '').replace(/[&<>]/g, (c) => ({ '&': '&amp;', '<': '&lt;', '>': '&gt;' })[c]);

    for (const msg of messages) {
      if (!msg?.id || this.failedOutboxIds.has(msg.id)) continue;
      const to = extractEmails(msg.toRecipients);
      const cc = extractEmails(msg.ccRecipients);
      const bcc = extractEmails(msg.bccRecipients);

      if (!to.length && !cc.length && !bcc.length) {
        logEvent('warn', 'outbox-skipped-no-recipient', { outlookIdPrefix: msg.id.slice(0, 8) });
        if (this.folders.draftsChildId && typeof this.graph.moveMessage === 'function') {
          const moved = await this.graph.moveMessage(msg.id, this.folders.draftsChildId);
          this.failedOutboxIds.add(moved?.id || msg.id);
        }
        continue;
      }

      try {
        const attachments = [];
        if (msg.hasAttachments && typeof this.graph.listMessageAttachments === 'function') {
          const rawAtts = await this.graph.listMessageAttachments(msg.id);
          for (const att of rawAtts) {
            if (att?.['@odata.type'] && att['@odata.type'] !== '#microsoft.graph.fileAttachment') continue;
            if (!att?.contentBytes) continue;
            attachments.push({
              filename: att.name || 'attachment',
              contentType: att.contentType || 'application/octet-stream',
              data: Buffer.from(att.contentBytes, 'base64'),
            });
          }
        }
        const contentType = String(msg.body?.contentType || 'html').toLowerCase();
        const bodyContent = String(msg.body?.content || '');
        const htmlBody = contentType === 'html' ? bodyContent : `<pre>${escapeHtml(bodyContent)}</pre>`;
        const from = this.config.mailcomEmail;

        await this.mailcom.mail.send({
          from,
          to,
          cc,
          bcc,
          subject: String(msg.subject || ''),
          htmlBody,
          attachments,
        });
        if (typeof this.graph.deleteMessage === 'function') {
          await this.graph.deleteMessage(msg.id);
        }
        logEvent('info', 'outbox-sent', {
          toCount: to.length,
          ccCount: cc.length,
          bccCount: bcc.length,
          attachments: attachments.length,
        });
      } catch (error) {
        logEvent('error', 'outbox-send-failed', {
          outlookIdPrefix: msg.id.slice(0, 8),
          errorType: error?.name || 'Error',
          status: error?.status,
        });
        if (this.folders.draftsChildId && typeof this.graph.moveMessage === 'function') {
          const moved = await this.graph.moveMessage(msg.id, this.folders.draftsChildId).catch(() => null);
          this.failedOutboxIds.add(moved?.id || msg.id);
        } else {
          this.failedOutboxIds.add(msg.id);
        }
      }
    }
  }

  async syncFromOutlook(outlookChangedIds) {
    const active = this.stateStore.activeItems();
    const useFolderScan = typeof this.graph.scanTaggedMessagesByFolders === 'function';
    let byMailcomId = null;
    let statesByOutlookId = null;

    if (useFolderScan) {
      byMailcomId = await this.graph.scanTaggedMessagesByFolders([
        this.folders.targetId,
        this.folders.inboxChildId,
        this.folders.sentChildId,
        this.folders.spamId,
        this.folders.archiveChildId,
        this.folders.trashChildId,
        this.folders.archiveId,
        this.folders.deletedId,
      ]);
    } else if (active.length) {
      statesByOutlookId = await this.graph.batchGetMessageStates(active.map((item) => item.outlookId));
    }

    // Build candidate list: all active items PLUS any previously mis-marked 'deleted' items
    // still physically present in Outlook Archive / Deleted Items / Mailcom folders.
    const candidates = new Map(active.map((item) => [item.mailcomId, item]));
    if (byMailcomId) {
      for (const [mailcomId, remote] of byMailcomId.entries()) {
        if (candidates.has(mailcomId)) continue;
        const existing = this.stateStore.get(mailcomId);
        if (!existing || existing.status === 'deleted') {
          candidates.set(mailcomId, {
            mailcomId,
            outlookId: remote.outlookId,
            status: 'active',
            sourceKind: existing?.sourceKind || 'inbox',
            sourceFolderId: existing?.sourceFolderId || this.mailcomInboxFolderId,
            isRead: remote.isRead,
          });
        }
      }
    }
    if (!candidates.size) return false;

    let dirty = false;

    for (const item of candidates.values()) {
      const remote = byMailcomId
        ? (byMailcomId.get(item.mailcomId) || { status: 404 })
        : statesByOutlookId?.get(item.outlookId);
      if (!remote) continue;
      const currentOutlookId = remote.outlookId || item.outlookId;
      const currentKind = item.sourceKind || 'inbox';

      if (remote.status === 404) {
        if (currentKind === 'trash') {
          await this.safePermanentDeleteOnMailcom(item.mailcomId);
          this.stateStore.set(item.mailcomId, { ...item, status: 'purged' });
          logEvent('info', 'synced-permanent-delete-404', { mailcomIdPrefix: item.mailcomId.slice(0, 8) });
        } else {
          if (this.config.trashOnOutlookHardDelete) {
            await this.safeTrashOnMailcom(item.mailcomId);
          }
          this.stateStore.set(item.mailcomId, { ...item, status: 'deleted' });
          logEvent('info', 'synced-hard-delete-to-trash', { mailcomIdPrefix: item.mailcomId.slice(0, 8) });
        }
        outlookChangedIds.add(item.mailcomId);
        dirty = true;
        continue;
      }

      if (remote.parentFolderId === this.folders.deletedId) {
        if (currentKind === 'trash') {
          await this.safePermanentDeleteOnMailcom(item.mailcomId);
          if (typeof this.graph.deleteMessage === 'function') {
            await this.graph.deleteMessage(currentOutlookId);
          }
          this.stateStore.set(item.mailcomId, { ...item, outlookId: currentOutlookId, status: 'purged', isRead: remote.isRead });
          logEvent('info', 'synced-permanent-delete', { mailcomIdPrefix: item.mailcomId.slice(0, 8) });
        } else {
          await this.safeTrashOnMailcom(item.mailcomId);
          let nextOutlookId = currentOutlookId;
          if (this.folders.trashChildId && typeof this.graph.moveMessage === 'function') {
            const moved = await this.graph.moveMessage(currentOutlookId, this.folders.trashChildId);
            if (moved?.id) nextOutlookId = moved.id;
          }
          this.stateStore.set(item.mailcomId, {
            ...item,
            outlookId: nextOutlookId,
            sourceKind: 'trash',
            sourceFolderId: this.mailcomTrashFolderId,
            status: this.folders.trashChildId ? 'active' : 'deleted',
            isRead: remote.isRead,
          });
          logEvent('info', this.folders.trashChildId ? 'synced-delete-redirected' : 'synced-delete-to-trash', {
            mailcomIdPrefix: item.mailcomId.slice(0, 8),
          });
        }
        outlookChangedIds.add(item.mailcomId);
        dirty = true;
        continue;
      }

      if (this.folders.trashChildId && remote.parentFolderId === this.folders.trashChildId && currentKind !== 'trash') {
        await this.safeTrashOnMailcom(item.mailcomId);
        this.stateStore.set(item.mailcomId, {
          ...item,
          outlookId: currentOutlookId,
          sourceKind: 'trash',
          sourceFolderId: this.mailcomTrashFolderId,
          status: 'active',
          isRead: remote.isRead,
        });
        outlookChangedIds.add(item.mailcomId);
        dirty = true;
        logEvent('info', 'synced-move-to-trash', { mailcomIdPrefix: item.mailcomId.slice(0, 8) });
        continue;
      }

      const movedToBuiltinArchive = remote.parentFolderId === this.folders.archiveId;
      const movedToMailcomArchive = this.folders.archiveChildId && remote.parentFolderId === this.folders.archiveChildId;
      if ((movedToBuiltinArchive || movedToMailcomArchive) && currentKind !== 'archive') {
        assertBatchSuccess(
          await this.mailcom.actions.moveToFolder(item.mailcomId, this.mailcomArchiveFolderId),
          item.mailcomId,
        );
        let nextOutlookId = currentOutlookId;
        if (movedToBuiltinArchive && this.folders.archiveChildId && typeof this.graph.moveMessage === 'function') {
          const moved = await this.graph.moveMessage(currentOutlookId, this.folders.archiveChildId);
          if (moved?.id) nextOutlookId = moved.id;
        }
        this.stateStore.set(item.mailcomId, {
          ...item,
          outlookId: nextOutlookId,
          sourceKind: 'archive',
          sourceFolderId: this.mailcomArchiveFolderId,
          status: 'active',
          isRead: remote.isRead,
        });
        outlookChangedIds.add(item.mailcomId);
        dirty = true;
        logEvent('info', movedToBuiltinArchive ? 'synced-archive-redirected' : 'synced-archive-mailcom', {
          mailcomIdPrefix: item.mailcomId.slice(0, 8),
        });
        continue;
      }

      if (this.folders.spamId && remote.parentFolderId === this.folders.spamId && currentKind !== 'spam') {
        assertBatchSuccess(await this.mailcom.actions.markSpam(item.mailcomId), item.mailcomId);
        this.stateStore.set(item.mailcomId, {
          ...item,
          outlookId: currentOutlookId,
          sourceKind: 'spam',
          sourceFolderId: this.mailcomSpamFolderId,
          status: 'active',
          isRead: remote.isRead,
        });
        outlookChangedIds.add(item.mailcomId);
        dirty = true;
        logEvent('info', 'synced-move-to-spam', { mailcomIdPrefix: item.mailcomId.slice(0, 8) });
        continue;
      }

      const inboxFolderId = this.folders.inboxChildId || this.folders.targetId;
      if (remote.parentFolderId === inboxFolderId && (currentKind === 'spam' || currentKind === 'trash')) {
        if (currentKind === 'spam') {
          assertBatchSuccess(await this.mailcom.actions.markNotSpam(item.mailcomId), item.mailcomId);
        } else {
          assertBatchSuccess(await this.mailcom.actions.moveToFolder(item.mailcomId, this.mailcomInboxFolderId), item.mailcomId);
        }
        this.stateStore.set(item.mailcomId, {
          ...item,
          outlookId: currentOutlookId,
          sourceKind: 'inbox',
          sourceFolderId: this.mailcomInboxFolderId,
          status: 'active',
          isRead: remote.isRead,
        });
        outlookChangedIds.add(item.mailcomId);
        dirty = true;
        logEvent('info', currentKind === 'spam' ? 'synced-not-spam-to-inbox' : 'synced-restore-from-trash', {
          mailcomIdPrefix: item.mailcomId.slice(0, 8),
        });
        continue;
      }

      if (remote.isRead !== Boolean(item.isRead) || currentOutlookId !== item.outlookId) {
        if (remote.isRead !== Boolean(item.isRead)) {
          if (remote.isRead) assertBatchSuccess(await this.mailcom.actions.markRead(item.mailcomId), item.mailcomId);
          else assertBatchSuccess(await this.mailcom.actions.markUnread(item.mailcomId), item.mailcomId);
          logEvent('info', 'synced-read-to-mailcom', { mailcomIdPrefix: item.mailcomId.slice(0, 8), isRead: remote.isRead });
        }
        this.stateStore.set(item.mailcomId, { ...item, outlookId: currentOutlookId, isRead: remote.isRead });
        outlookChangedIds.add(item.mailcomId);
        dirty = true;
      }
    }
    return dirty;
  }

  async safeTrashOnMailcom(mailcomId) {
    try {
      const result = await this.mailcom.actions.moveToTrash(mailcomId);
      const entries = Object.entries(result || {});
      const status = entries[0]?.[1]?.status;
      if (entries.length === 1 && normalizeMailId(entries[0][0]) === mailcomId && status === 404) {
        logEvent('warn', 'mailcom-trash-already-missing', { mailcomIdPrefix: mailcomId.slice(0, 8), status });
        return;
      }
      assertBatchSuccess(result, mailcomId);
    } catch (error) {
      if (error?.status === 404) {
        logEvent('warn', 'mailcom-trash-already-missing', { mailcomIdPrefix: mailcomId.slice(0, 8), status: 404 });
        return;
      }
      logEvent('error', 'mailcom-trash-failed', {
        mailcomIdPrefix: mailcomId.slice(0, 8),
        errorType: error?.name || 'Error',
        status: error?.status,
        message: error?.message,
      });
      throw error;
    }
  }

  async safePermanentDeleteOnMailcom(mailcomId) {
    try {
      await this.mailcom.actions.deletePermanent(mailcomId);
    } catch (error) {
      if (error?.status === 404) {
        logEvent('warn', 'mailcom-permanent-delete-already-missing', { mailcomIdPrefix: mailcomId.slice(0, 8) });
        return;
      }
      logEvent('error', 'mailcom-permanent-delete-failed', {
        mailcomIdPrefix: mailcomId.slice(0, 8),
        errorType: error?.name || 'Error',
        status: error?.status,
      });
      throw error;
    }
  }

  async syncFromMailcom(outlookChangedIds) {
    let globalMaxSeen = this.stateStore.getLastPollAt();
    let dirty = false;

    for (const source of this.monitoredSources) {
      const kindPollAt = typeof this.stateStore.getLastPollAtForKind === 'function'
        ? this.stateStore.getLastPollAtForKind(source.kind)
        : this.stateStore.getLastPollAt();
      const cutoff = kindPollAt > 0 ? Math.max(0, kindPollAt - this.config.lookbackMs) : 0;
      let kindMaxSeen = kindPollAt;
      const response = await this.mailcom.mail.listByFolder(source.folderId, {
        amount: 50,
        orderBy: 'INTERNALDATE desc',
        format: 'messages',
        tagsShowAll: true,
      });
      const messages = [...(response?.mail || [])].reverse();

      for (const message of messages) {
        const mailcomId = mailIdOf(message);
        if (!mailcomId) continue;
        const msgTime = internalDateOf(message);
        const msgRead = Boolean(message.attribute?.read);

        if (this.stateStore.has(mailcomId)) {
          const existing = this.stateStore.get(mailcomId);
          if (existing.status === 'active' && !outlookChangedIds.has(mailcomId) && msgRead !== Boolean(existing.isRead)) {
            await this.graph.setRead(existing.outlookId, msgRead);
            this.stateStore.set(mailcomId, { ...existing, isRead: msgRead });
            dirty = true;
            logEvent('info', 'synced-read-to-outlook', { mailcomIdPrefix: mailcomId.slice(0, 8), isRead: msgRead });
          }
          continue;
        }

        if (cutoff > 0 && msgTime > 0 && msgTime < cutoff) continue;

        const htmlBody = await this.mailcom.mail.getBody(mailcomId, { format: 'html', markRead: false });
        const header = message.mailHeader || {};
        const created = await this.graph.createReceivedMessage({
          folderId: source.outlookFolderId,
          mailcomId,
          from: header.from,
          to: header.to,
          cc: header.cc,
          subject: header.subject || '',
          htmlBody,
          receivedAtMs: msgTime || Date.now(),
          isRead: msgRead,
        });

        const attachments = this.mailcom.attachments.listFromMessage(message).filter((a) => a.attachmentURI);
        for (const att of attachments) {
          const size = Number(att.size || att.attachmentSize) || 0;
          if (size > MAX_SIMPLE_ATTACHMENT_BYTES) {
            logEvent('warn', 'attachment-skipped-too-large', { mailcomIdPrefix: mailcomId.slice(0, 8), size });
            continue;
          }
          const downloaded = await this.mailcom.attachments.download(mailcomId, att.attachmentURI);
          const buf = Buffer.from(downloaded.data);
          if (buf.length > MAX_SIMPLE_ATTACHMENT_BYTES) {
            logEvent('warn', 'attachment-skipped-too-large', { mailcomIdPrefix: mailcomId.slice(0, 8), size: buf.length });
            continue;
          }
          await this.graph.addFileAttachment(created.id, {
            name: att.filename || 'attachment',
            contentType: att.contentType || 'application/octet-stream',
            contentBytes: buf.toString('base64'),
          });
        }

        this.stateStore.set(mailcomId, {
          outlookId: created.id,
          status: 'active',
          isRead: msgRead,
          sourceKind: source.kind,
          sourceFolderId: source.folderId,
        });
        if (msgTime > kindMaxSeen) kindMaxSeen = msgTime;
        if (msgTime > globalMaxSeen) globalMaxSeen = msgTime;
        dirty = true;
        logEvent('info', 'synced-new-mail', {
          mailcomIdPrefix: mailcomId.slice(0, 8),
          source: source.kind,
          attachments: attachments.length,
        });
      }

      if (kindMaxSeen > kindPollAt && typeof this.stateStore.setLastPollAtForKind === 'function') {
        this.stateStore.setLastPollAtForKind(source.kind, kindMaxSeen);
        dirty = true;
      }
    }

    if (globalMaxSeen > this.stateStore.getLastPollAt()) {
      this.stateStore.setLastPollAt(globalMaxSeen);
      dirty = true;
    }
    return dirty;
  }
}
