import * as fs from 'node:fs/promises';
import { constants, readFileSync } from 'node:fs';
import { join, resolve, isAbsolute } from 'node:path';
import { randomUUID } from 'node:crypto';
import { Failure, cause, requireValue } from './errors.js';
import { encode, parse, object, text, integer } from './json.js';

export type Files = Pick<typeof fs, 'mkdir' | 'mkdtemp' | 'lstat' | 'stat' | 'open' | 'rename' | 'unlink' | 'rmdir' | 'readdir'>;
export interface LockOwner { pid: number; owner: string }
export interface System {
  now(): number;
  uuid(): string;
  uid: number;
  pid: number;
  alive(pid: number): boolean | undefined;
  wait(ms: number): Promise<void>;
}
export const system: System = {
  now: Date.now, uuid: randomUUID, uid: process.getuid?.() ?? -1, pid: process.pid,
  alive(pid) {
    try {
      process.kill(pid, 0);
      if (process.platform !== 'linux') return true;
      const stat = readFileSync('/proc/' + pid + '/stat', 'utf8');
      const processState = stat[stat.lastIndexOf(')') + 2];
      return processState !== 'Z' && processState !== 'X';
    }
    catch (error) { return ['ESRCH', 'ENOENT'].includes(cause(error)) ? false : undefined; }
  },
  wait: ms => new Promise(resolveWait => setTimeout(resolveWait, ms)),
};

export class State {
  readonly root: string;
  constructor(root: string, readonly io: Files = fs, readonly sys: System = system) {
    requireValue(isAbsolute(root), 'absolute_state_directory_required');
    this.root = resolve(root);
  }
  path(name: string): string {
    requireValue(/^[A-Za-z0-9_.-]+$/.test(name) && name !== '.' && name !== '..', 'invalid_state_name');
    return join(this.root, name);
  }
  async ensure(): Promise<void> {
    requireValue(this.sys.uid >= 0, 'posix_permissions_required');
    await this.io.mkdir(this.root, { recursive: true, mode: 0o700 });
    await this.check(this.root, true);
  }
  async check(path: string, directory = false, fileMode: 0o600 | 0o700 = 0o600): Promise<void> {
    const info = await this.io.lstat(path);
    const mode = directory ? 0o700 : fileMode;
    // An atomic replacement can unlink a private inode after lookup while its snapshot remains valid.
    requireValue((directory ? info.isDirectory() : info.isFile()) && !info.isSymbolicLink() && info.uid === this.sys.uid && (info.mode & 0o7777) === mode && (directory || info.nlink <= 1), 'state_unsafe', {
      path_kind: directory ? 'state_directory' : 'state_file', entry: path === this.root ? '.' : path.slice(this.root.length + 1), expected_mode: mode.toString(8), observed_mode: (info.mode & 0o7777).toString(8), expected_uid: this.sys.uid, observed_uid: info.uid, observed_links: info.nlink, observed_type: info.isSymbolicLink() ? 'symlink' : info.isDirectory() ? 'directory' : info.isFile() ? 'file' : 'other',
    });
  }
  async read(name: string, mode: 0o600 | 0o700 = 0o600): Promise<string | undefined> {
    await this.check(this.root, true);
    const path = this.path(name);
    try {
      await this.check(path, false, mode);
      const f = await this.io.open(path, constants.O_RDONLY | constants.O_NOFOLLOW);
      try {
        const info = await f.stat();
        requireValue(info.isFile() && info.uid === this.sys.uid && (info.mode & 0o7777) === mode && info.nlink <= 1, 'state_unsafe', { entry: name, expected_mode: mode.toString(8), observed_mode: (info.mode & 0o7777).toString(8), expected_uid: this.sys.uid, observed_uid: info.uid, observed_links: info.nlink });
        requireValue(info.size <= 16 * 1024 * 1024, 'state_file_too_large');
        return await f.readFile('utf8');
      } finally { await f.close(); }
    } catch (error) { if (cause(error) === 'ENOENT') return undefined; throw error; }
  }
  async write(name: string, value: string, mode: 0o600 | 0o700 = 0o600): Promise<void> {
    await this.check(this.root, true);
    const target = this.path(name);
    try { await this.check(target, false, mode); } catch (error) { if (cause(error) !== 'ENOENT') throw error; }
    const tmp = this.path(`.${name}.${this.sys.uuid()}.tmp`);
    const f = await this.io.open(tmp, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, mode);
    try { await f.writeFile(value); await f.sync(); } finally { await f.close(); }
    await this.io.rename(tmp, target);
    const directory = await this.io.open(this.root, constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
    try { await directory.sync(); } finally { await directory.close(); }
  }
  async remove(name: string): Promise<void> {
    if (await this.read(name) !== undefined) await this.io.unlink(this.path(name));
  }
  async archive(name: string, archived: string, content: string): Promise<void> {
    requireValue((await this.read(name)) === content && (await this.read(archived)) === undefined, 'archive_state_changed');
    await this.io.rename(this.path(name), this.path(archived));
    const directory = await this.io.open(this.root, constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
    try { await directory.sync(); } finally { await directory.close(); }
  }
  async child(name: string): Promise<State> {
    const child = new State(this.path(name), this.io, this.sys);
    await child.ensure();
    return child;
  }
  async list(): Promise<string[]> {
    await this.check(this.root, true);
    return await this.io.readdir(this.root);
  }
  async lockOwner(name: string): Promise<LockOwner | undefined> {
    const lock = new State(this.path(`${name}.lock`), this.io, this.sys);
    try {
      const raw = await lock.read('owner.json');
      requireValue(raw, 'lock_owner_ambiguous', { lock: name });
      const saved = object(parse(raw));
      const pid = integer(saved.pid);
      requireValue(pid > 0 && typeof saved.owner === 'string' && saved.owner.length > 0, 'lock_owner_ambiguous', { lock: name });
      return { pid, owner: saved.owner };
    } catch (error) {
      if (cause(error) === 'ENOENT') return undefined;
      throw error;
    }
  }
  async lock(name: string, wait = true): Promise<() => Promise<void>> {
    const path = this.path(`${name}.lock`);
    const token = this.sys.uuid();
    const waitBudget = wait ? 10_000 : 0;
    const deadline = this.sys.now() + waitBudget;
    for (;;) {
      await this.check(this.root, true);
      try {
        await this.io.mkdir(path, { mode: 0o700 });
        const owner = new State(path, this.io, this.sys);
        await owner.write('owner.json', encode({ pid: this.sys.pid, owner: token }));
        return async () => {
          const current = object(parse((await owner.read('owner.json')) ?? '{}'));
          requireValue(current.owner === token, 'lock_owner_changed');
          await owner.remove('owner.json');
          await this.io.rmdir(path);
        };
      } catch (error) {
        if (cause(error) !== 'EEXIST') throw error;
      }
      const owner = new State(path, this.io, this.sys);
      let raw: string | undefined;
      try { await owner.check(path, true); raw = await owner.read('owner.json'); }
      catch (error) { if (cause(error) === 'ENOENT') continue; throw error; }
      if (raw) {
        const value = object(parse(raw));
        const pid = integer(value.pid);
        requireValue(pid > 0, 'lock_owner_ambiguous');
        text(value.owner);
        if (this.sys.alive(pid) === false) {
          // The recovery guard serializes stale-owner deletion; an abandoned guard fails closed.
          const guard = this.path('recovery.lock');
          try {
            await this.io.mkdir(guard, { mode: 0o700 });
          } catch (error) { throw new Failure('lock_recovery_ambiguous', { cause: cause(error) }); }
          try {
            const current = await owner.read('owner.json');
            if (current === raw) { await owner.remove('owner.json'); await this.io.rmdir(path); }
          } finally { await this.io.rmdir(guard); }
          continue;
        }
      }
      if (this.sys.now() >= deadline) throw new Failure(wait ? 'state_lock_timeout' : 'subscriber_already_running', { lock: name, wait_budget_ms: waitBudget });
      await this.sys.wait(20);
    }
  }
  async withLock<T>(name: string, action: () => Promise<T>): Promise<T> {
    const release = await this.lock(name);
    try { return await action(); } finally { await release(); }
  }
}
