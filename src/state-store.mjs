import { readJsonFile, writeJsonAtomic } from './config.mjs';

const STATE_VERSION = 1;
const MAX_PRUNED_RECORDS = 5000;

export class StateStore {
  constructor(path) {
    this.path = path;
    this.state = {
      version: STATE_VERSION,
      lastPollAt: 0,
      lastPollByKind: {},
      folders: {},
      items: {},
    };
  }

  async load() {
    const saved = await readJsonFile(this.path);
    if (saved && saved.version === STATE_VERSION && saved.items && typeof saved.items === 'object') {
      this.state = {
        version: STATE_VERSION,
        lastPollAt: Number(saved.lastPollAt) || 0,
        lastPollByKind: saved.lastPollByKind && typeof saved.lastPollByKind === 'object' ? saved.lastPollByKind : {},
        folders: saved.folders && typeof saved.folders === 'object' ? saved.folders : {},
        items: saved.items,
      };
    }
    return this.state;
  }

  getLastPollAtForKind(kind) {
    if (kind && Object.hasOwn(this.state.lastPollByKind, kind)) {
      return Number(this.state.lastPollByKind[kind]) || 0;
    }
    return this.state.lastPollAt;
  }

  setLastPollAtForKind(kind, timestamp) {
    if (!kind) return;
    const prev = this.getLastPollAtForKind(kind);
    this.state.lastPollByKind[kind] = Math.max(prev, Number(timestamp) || 0);
  }

  get(mailcomId) {
    return this.state.items[mailcomId];
  }

  has(mailcomId) {
    return Object.hasOwn(this.state.items, mailcomId);
  }

  set(mailcomId, record) {
    this.state.items[mailcomId] = { ...record, updatedAt: Date.now() };
  }

  activeItems() {
    return Object.entries(this.state.items)
      .filter(([, item]) => item.status === 'active' && item.outlookId)
      .map(([mailcomId, item]) => ({ mailcomId, ...item }));
  }

  getLastPollAt() {
    return this.state.lastPollAt;
  }

  setLastPollAt(timestamp) {
    this.state.lastPollAt = Math.max(this.state.lastPollAt, Number(timestamp) || 0);
  }

  getFolderIds() {
    return this.state.folders;
  }

  setFolderIds(folders) {
    this.state.folders = { ...this.state.folders, ...folders };
  }

  pruneOldClosed() {
    const entries = Object.entries(this.state.items);
    if (entries.length <= MAX_PRUNED_RECORDS) return;
    const closed = entries
      .filter(([, item]) => item.status !== 'active')
      .sort((a, b) => (a[1].updatedAt || 0) - (b[1].updatedAt || 0));
    const toRemove = Math.max(0, entries.length - MAX_PRUNED_RECORDS);
    for (let i = 0; i < Math.min(toRemove, closed.length); i++) {
      delete this.state.items[closed[i][0]];
    }
  }

  async save() {
    this.pruneOldClosed();
    await writeJsonAtomic(this.path, this.state);
  }
}
