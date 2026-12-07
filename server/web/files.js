/* global Vue */
'use strict';

const { createApp, h, ref } = Vue;

const languages = {
  en: {
    files: 'Files', signIn: 'Sign in', signOut: 'Sign out', username: 'Username', password: 'Password',
    otp: 'Authenticator or recovery code', personal: 'Personal files', shared: 'Shared folders',
    home: 'Root', empty: 'This folder is empty.', newFolder: 'New folder', upload: 'Upload file',
    refresh: 'Refresh', name: 'Name', type: 'Type', size: 'Size', folder: 'Folder', file: 'File',
    actions: 'Actions', download: 'Download', rename: 'Rename', remove: 'Move to trash',
    replace: 'Replace', cancel: 'Cancel', save: 'Save', fileName: 'File or folder name',
    more: 'Load more', loading: 'Working…', unauthorized: 'Sign in to continue.',
    denied: 'You do not have permission for this action.', conflict: 'The file or folder changed. Refresh and try again.',
    failed: 'The request could not be completed.', tooLarge: 'This file exceeds the upload limit.',
    capacity: 'Storage or quota is full.', invalid: 'Use a single name without slashes or dot segments.',
    device: 'Web file manager', admin: 'Server status', selected: 'Current folder',
    trash: 'Trash', versions: 'Versions', restore: 'Restore a copy', current: 'Current version',
    date: 'Date', close: 'Close', destination: 'Restore to (relative path from the resource root)',
    noEntries: 'No entries.', preview: 'Preview',
    search: 'Search by name', searchResults: 'Search results', uploadFolder: 'Upload folder',
    partialUpload: 'Folder upload stopped. Files already uploaded remain in the destination.',
  },
  ru: {
    files: 'Файлы', signIn: 'Войти', signOut: 'Выйти', username: 'Имя пользователя', password: 'Пароль',
    otp: 'Код приложения или восстановления', personal: 'Личные файлы', shared: 'Общие папки',
    home: 'Корень', empty: 'Эта папка пуста.', newFolder: 'Новая папка', upload: 'Загрузить файл',
    refresh: 'Обновить', name: 'Имя', type: 'Тип', size: 'Размер', folder: 'Папка', file: 'Файл',
    actions: 'Действия', download: 'Скачать', rename: 'Переименовать', remove: 'В корзину',
    replace: 'Заменить', cancel: 'Отмена', save: 'Сохранить', fileName: 'Имя файла или папки',
    more: 'Загрузить ещё', loading: 'Выполняется…', unauthorized: 'Войдите, чтобы продолжить.',
    denied: 'Недостаточно прав для этого действия.', conflict: 'Файл или папка изменились. Обновите список и повторите.',
    failed: 'Не удалось выполнить запрос.', tooLarge: 'Файл превышает лимит загрузки.',
    capacity: 'Хранилище заполнено или исчерпана квота.', invalid: 'Введите одно имя без косых черт и сегментов из точек.',
    device: 'Веб-клиент', admin: 'Состояние сервера', selected: 'Текущая папка',
    trash: 'Корзина', versions: 'Версии', restore: 'Восстановить копию', current: 'Текущая версия',
    date: 'Дата', close: 'Закрыть', destination: 'Путь восстановления от корня ресурса',
    noEntries: 'Нет записей.', preview: 'Просмотр',
    search: 'Поиск по имени', searchResults: 'Результаты поиска', uploadFolder: 'Загрузить папку',
    partialUpload: 'Загрузка папки остановлена. Уже загруженные файлы остались в папке назначения.',
  },
};

const encode = encodeURIComponent;
const pathURL = (group, resource, path) => '/api/v1/' + group + '/' + encode(resource) + '/' + path.map(encode).join('/');
const match = revision => ({ 'If-Match': '"' + revision + '"' });
const absent = { 'If-None-Match': '*' };
const json = value => ({ headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(value) });

createApp({
  setup() {
    const language = ref(new URLSearchParams(location.search).get('lang') === 'ru' ? 'ru' : 'en');
    const t = key => languages[language.value][key];
    document.documentElement.lang = language.value;
    const token = ref('');
    const account = ref(null);
    const resources = ref([]);
    const active = ref(null);
    const path = ref([]);
    const rows = ref([]);
    const next = ref('');
    const revision = ref('');
    const error = ref('');
    const working = ref(false);
    const editor = ref(null);
    const panel = ref(null);
    const restore = ref(null);
    const uploadInput = ref(null);
    const folderInput = ref(null);
    let uploadTarget = null;

    async function request(url, options = {}) {
      const headers = new Headers(options.headers);
      if (token.value) headers.set('Authorization', 'Bearer ' + token.value);
      const response = await fetch(url, { ...options, headers, cache: 'no-store', credentials: 'omit', redirect: 'error' });
      if (!response.ok) {
        if (response.status === 401 && token.value) {
          token.value = '';
          account.value = null;
        }
        const messages = { 401: 'unauthorized', 403: 'denied', 409: 'conflict', 413: 'tooLarge', 507: 'capacity' };
        throw new Error(t(messages[response.status] || 'failed'));
      }
      return response;
    }

    async function act(action) {
      if (working.value) return;
      working.value = true;
      error.value = '';
      try { await action(); }
      catch (failure) { error.value = failure instanceof TypeError ? t('failed') : failure.message; }
      finally { working.value = false; }
    }

    async function signIn(event) {
      event.preventDefault();
      const form = event.target;
      const data = new FormData(form);
      await act(async () => {
        const login = await request('/api/v1/auth/login', {
          method: 'POST',
          ...json({ username: data.get('username'), password: data.get('password'), code: data.get('code'), device: t('device') }),
        });
        token.value = (await login.json()).token;
        try {
          account.value = await (await request('/api/v1/auth/me')).json();
          resources.value = await (await request('/api/v1/storage-resources')).json();
          await navigate(resources.value[0], []);
        } catch (failure) {
          token.value = '';
          account.value = null;
          throw failure;
        }
      });
      form.reset();
    }

    async function navigate(resource, parts) {
      if (!resource) return;
      const page = await (await request(pathURL('storage-children', resource.id, parts))).json();
      active.value = resource;
      path.value = parts;
      rows.value = page.entries;
      next.value = page.next || '';
      revision.value = page.revision;
      editor.value = null;
      panel.value = null;
      restore.value = null;
    }

    async function more() {
      const page = await (await request(pathURL('storage-children', active.value.id, path.value) + '?after=' + encode(next.value),
        { headers: match(revision.value) })).json();
      rows.value = rows.value.concat(page.entries);
      next.value = page.next || '';
    }

    async function saveName(event) {
      event.preventDefault();
      const name = new FormData(event.target).get('name');
      if (!name || name === '.' || name === '..' || /[\/\\\0]/.test(name)) {
        error.value = t('invalid');
        return;
      }
      const row = editor.value.row;
      await act(async () => {
        const resource = active.value.id;
        if (row) {
          const kind = row.is_directory ? 'storage-folder-move' : 'storage-move';
          const body = json({ destination_resource: resource, destination_path: [...path.value, name].join('/'), destination_absent: true });
          await request(pathURL(kind, resource, [...path.value, row.name]),
            { ...body, method: 'POST', headers: { ...body.headers, ...match(row.revision) } });
        } else {
          await request(pathURL('storage-folders', resource, [...path.value, name]), { method: 'PUT', headers: absent });
        }
        await navigate(active.value, path.value);
      });
    }

    function chooseUpload(row = null) {
      uploadTarget = { row, resource: active.value.id, path: [...path.value] };
      uploadInput.value.click();
    }

    function uploadFile(event) {
      const file = event.target.files[0];
      event.target.value = '';
      const target = uploadTarget;
      uploadTarget = null;
      if (!file || !target) return;
      void act(async () => {
        await request(pathURL('storage', target.resource, [...target.path, target.row?.name || file.name]),
          { method: 'PUT', headers: target.row ? match(target.row.revision) : absent, body: file });
        await navigate(active.value, path.value);
      });
    }

    function remove(row) {
      return act(async () => {
        const kind = row.is_directory ? 'storage-folders' : 'storage';
        const suffix = row.is_directory ? '?recursive=true' : '';
        await request(pathURL(kind, active.value.id, [...path.value, row.name]) + suffix,
          { method: 'DELETE', headers: match(row.revision) });
        await navigate(active.value, path.value);
      });
    }

    function download(row) {
      if (row.is_directory) {
        return act(async () => {
          const response = await request(pathURL('storage-archive', active.value.id, [...path.value, row.name]),
            { headers: match(row.revision) });
          saveDownload(await response.blob(), row.name + '.zip');
        });
      }
      return downloadRevision([...path.value, row.name], row.revision);
    }

    function downloadRevision(parts, selectedRevision) {
      return act(async () => {
        const response = await request(pathURL('storage', active.value.id, parts) + '?revision=' + encode(selectedRevision));
        saveDownload(await response.blob(), parts.at(-1));
      });
    }

    function saveDownload(blob, name) {
      const url = URL.createObjectURL(blob);
      const link = document.createElement('a');
      link.href = url;
      link.download = name;
      link.click();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
    }

    async function openTrash() {
      const entries = await (await request('/api/v1/storage-trash/' + encode(active.value.id))).json();
      panel.value = { title: t('trash'), entries };
      restore.value = null;
    }

    async function openVersions(row) {
      const parts = [...path.value, row.name];
      const entries = await (await request(pathURL('storage-versions', active.value.id, parts))).json();
      panel.value = { title: t('versions') + ' · ' + row.name,
        entries: entries.map(entry => ({ ...entry, path: parts.join('/') })) };
      restore.value = null;
    }

    function canPreview(row) {
      return !row.is_directory && row.size <= 262144 && /\.(txt|md|log|csv|json|xml|yaml|yml)$/i.test(row.name);
    }

    async function openPreview(row) {
      const response = await request(pathURL('storage', active.value.id, [...path.value, row.name]) + '?revision=' + encode(row.revision));
      panel.value = { title: row.name, preview: await response.text() };
      restore.value = null;
    }

    async function restoreEntry(event) {
      event.preventDefault();
      const target = new FormData(event.target).get('destination');
      const parts = target.split('/');
      if (parts.some(part => !part || part === '.' || part === '..' || /[\\\0]/.test(part))) {
        error.value = t('invalid');
        return;
      }
      const entry = restore.value;
      await act(async () => {
        const kind = entry.is_directory ? 'storage-folder-restore' : 'storage-restore';
        const body = json({ source_path: entry.path, revision: entry.revision });
        await request(pathURL(kind, active.value.id, parts), { ...body, method: 'POST', headers: { ...body.headers, ...absent } });
        await navigate(active.value, parts.slice(0, -1));
      });
    }

    async function search(event) {
      event.preventDefault();
      const query = new FormData(event.target).get('query').trim().toLocaleLowerCase(language.value);
      if (!query) return;
      await act(async () => {
        const entries = [];
        const seen = new Set();
        const base = '/api/v1/sync/snapshot/' + encode(active.value.id) + '?limit=500';
        let cursor = '';
        do {
          const page = await (await request(base + (cursor ? '&cursor=' + encode(cursor) : ''))).json();
          for (const entry of page.entries) {
            if (entry.path.split('/').at(-1).toLocaleLowerCase(language.value).includes(query)) {
              entries.push({ ...entry, is_directory: entry.directory });
              if (entries.length === 100) break;
            }
          }
          cursor = page.next || '';
          if (cursor && seen.has(cursor)) throw new Error(t('failed'));
          seen.add(cursor);
        } while (cursor && entries.length < 100);
        panel.value = { title: t('searchResults'), entries, search: true };
        restore.value = null;
      });
    }

    function uploadFolder(event) {
      const files = Array.from(event.target.files);
      event.target.value = '';
      if (!files.length) return;
      const resource = active.value.id;
      const destination = [...path.value];
      const directories = new Map();
      const items = files.map(file => {
        const parts = file.webkitRelativePath.split('/');
        if (parts.length < 2 || parts.some(part => !part || part === '.' || part === '..' || /[\\\0]/.test(part)))
          return null;
        for (let depth = 1; depth < parts.length; depth++) {
          const directory = parts.slice(0, depth);
          directories.set(directory.join('/'), directory);
        }
        return { parts, file };
      });
      if (items.some(item => item === null)) {
        error.value = t('invalid');
        return;
      }
      void act(async () => {
        let created = false;
        try {
          for (const directory of [...directories.values()].sort((left, right) => left.length - right.length)) {
            await request(pathURL('storage-folders', resource, [...destination, ...directory]), { method: 'PUT', headers: absent });
            created = true;
          }
          for (const item of items) {
            await request(pathURL('storage', resource, [...destination, ...item.parts]),
              { method: 'PUT', headers: absent, body: item.file });
          }
        } catch (failure) {
          if (created) throw new Error(t('partialUpload') + ' ' + failure.message);
          throw failure;
        }
        await navigate(active.value, path.value);
      });
    }

    const button = (text, click, attrs = {}) => h('button', { type: 'button', disabled: working.value, onClick: click, ...attrs }, text);
    const field = (label, name, type, attrs) => h('label', [h('span', label), h('input', { name, type, ...attrs })]);
    const message = () => error.value ? h('p', { class: 'error', role: 'alert' }, error.value) : null;
    const resourceLabel = resource => resource.id.startsWith('personal:') ? t('personal') : resource.id;
    const formatSize = value => new Intl.NumberFormat(language.value, { style: 'unit', unit: 'byte', notation: 'compact' }).format(value);

    return () => h('div', { class: account.value ? 'workspace' : 'welcome' }, [
      h('header', { class: 'topbar' }, [
        h('a', { class: 'brand', href: '/files' + (language.value === 'ru' ? '?lang=ru' : '') },
          [h('span', { class: 'brand-icon', 'aria-hidden': 'true' }, '▰'), 'Personal Drive']),
        h('div', { class: 'top-actions' }, [
          account.value?.admin ? h('a', { href: '/?lang=' + language.value }, t('admin')) : null,
          button(language.value === 'ru' ? 'English' : 'Русский', () => {
            language.value = language.value === 'en' ? 'ru' : 'en';
            document.documentElement.lang = language.value;
            history.replaceState(null, '', '/files?lang=' + language.value);
            error.value = '';
          }),
          account.value ? button(t('signOut'), () => act(async () => {
            try { await request('/api/v1/auth/session', { method: 'DELETE' }); }
            finally { token.value = ''; account.value = null; resources.value = []; rows.value = []; }
          })) : null,
        ]),
      ]),
      !account.value ? h('main', { class: 'login' }, [
        h('h1', t('signIn')),
        message(),
        h('form', { onSubmit: signIn }, [
          field(t('username'), 'username', 'text', { required: true, autocomplete: 'username' }),
          field(t('password'), 'password', 'password', { required: true, autocomplete: 'current-password' }),
          field(t('otp'), 'code', 'text', { autocomplete: 'one-time-code' }),
          h('button', { class: 'primary', type: 'submit', disabled: working.value }, t(working.value ? 'loading' : 'signIn')),
        ]),
      ]) : h('div', { class: 'layout' }, [
        h('aside', [
          h('nav', { 'aria-label': t('shared') }, resources.value.map(resource =>
            button(resourceLabel(resource), () => act(() => navigate(resource, [])),
              { key: resource.id, class: 'resource', 'aria-current': active.value?.id === resource.id ? 'page' : null }))),
          h('div', { class: 'account' }, account.value.username),
        ]),
        h('main', { class: 'content', 'aria-busy': working.value }, [
          h('div', { class: 'content-heading' }, [
            h('div', [
              h('nav', { class: 'crumbs', 'aria-label': t('selected') }, [
                button(t('home'), () => act(() => navigate(active.value, []))),
                ...path.value.map((part, index) => h('span', { key: index }, [
                  h('span', { 'aria-hidden': 'true' }, '/'),
                  button(part, () => act(() => navigate(active.value, path.value.slice(0, index + 1)))),
                ])),
              ]),
              h('h1', path.value.at(-1) || (active.value ? resourceLabel(active.value) : t('files'))),
            ]),
            h('div', { class: 'toolbar' }, [
              button(t('refresh'), () => act(() => navigate(active.value, path.value))),
              button(t('trash'), () => act(openTrash)),
              active.value?.permission >= 2 ? button(t('newFolder'), () => { editor.value = { row: null }; }) : null,
              active.value?.permission >= 2 ? button(t('upload'), () => chooseUpload(), { class: 'primary' }) : null,
              active.value?.permission >= 2 ? button(t('uploadFolder'), () => folderInput.value.click()) : null,
              h('input', { type: 'file', hidden: true, ref: uploadInput, onChange: uploadFile }),
              h('input', { type: 'file', hidden: true, webkitdirectory: '', multiple: true, ref: folderInput, onChange: uploadFolder }),
            ]),
          ]),
          h('form', { class: 'file-search', role: 'search', onSubmit: search }, [
            h('input', { name: 'query', type: 'search', required: true, 'aria-label': t('search'), placeholder: t('search') }),
            h('button', { type: 'submit', disabled: working.value }, t('search')),
          ]),
          message(),
          panel.value ? h('section', { class: 'details', 'aria-label': panel.value.title }, [
            h('header', [h('h2', panel.value.title), button(t('close'), () => { panel.value = null; restore.value = null; })]),
            panel.value.preview != null ? h('pre', panel.value.preview) : null,
            panel.value.entries?.length === 0 ? h('p', t('noEntries')) : null,
            panel.value.entries?.length ? h('ul', panel.value.entries.map(entry => h('li', { key: entry.revision }, [
              h('div', [
                h('strong', entry.path),
                h('div', { class: 'muted' }, [
                  entry.current ? t('current') : (entry.deleted_at || entry.superseded_at)
                    ? new Intl.DateTimeFormat(language.value, { dateStyle: 'medium', timeStyle: 'short' }).format((entry.deleted_at || entry.superseded_at) * 1000)
                    : '',
                  entry.size == null ? '' : ' · ' + formatSize(entry.size),
                ]),
              ]),
              h('div', { class: 'row-actions' }, [
                entry.is_directory ? null : button(t('download'), () => downloadRevision(entry.path.split('/'), entry.revision)),
                panel.value.search && entry.is_directory
                  ? button(t('folder'), () => act(() => navigate(active.value, entry.path.split('/')))) : null,
                !panel.value.search && active.value?.permission >= 2 ? button(t('restore'), () => { restore.value = entry; }) : null,
              ]),
            ]))) : null,
            restore.value ? h('form', { class: 'editor', key: restore.value.revision, onSubmit: restoreEntry }, [
              field(t('destination'), 'destination', 'text', { required: true,
                value: restore.value.deleted_at ? restore.value.path : restore.value.path + ' (restored)' }),
              h('button', { type: 'submit', class: 'primary', disabled: working.value }, t('restore')),
              button(t('cancel'), () => { restore.value = null; }),
            ]) : null,
          ]) : null,
          editor.value ? h('form', { class: 'editor', onSubmit: saveName }, [
            field(t('fileName'), 'name', 'text', { required: true, value: editor.value.row?.name || '' }),
            h('button', { class: 'primary', type: 'submit', disabled: working.value }, t('save')),
            button(t('cancel'), () => { editor.value = null; }),
          ]) : null,
          h('div', { class: 'listing' }, rows.value.length ? h('table', [
            h('thead', h('tr', ['name', 'type', 'size', 'actions'].map(key => h('th', { scope: 'col' }, t(key))))),
            h('tbody', rows.value.map(row => h('tr', { key: row.name }, [
              h('td', [h('span', { class: ['item-icon', row.is_directory ? 'directory' : 'document'], 'aria-hidden': 'true' },
                row.is_directory ? '▰' : '▤'),
              button(row.name, () => row.is_directory ? act(() => navigate(active.value, [...path.value, row.name])) : download(row),
                { class: 'item-name' })]),
              h('td', { class: 'muted' }, t(row.is_directory ? 'folder' : 'file')),
              h('td', { class: 'muted' }, row.size == null ? '—' : formatSize(row.size)),
              h('td', { class: 'row-actions' }, [
                button(t('download'), () => download(row)),
                canPreview(row) ? button(t('preview'), () => act(() => openPreview(row))) : null,
                row.is_directory ? null : button(t('versions'), () => act(() => openVersions(row))),
                active.value?.permission >= 2 ? button(t('rename'), () => { editor.value = { row }; }) : null,
                active.value?.permission >= 2 && !row.is_directory ? button(t('replace'), () => chooseUpload(row)) : null,
                active.value?.permission >= 2 ? button(t('remove'), () => remove(row)) : null,
              ]),
            ]))),
          ]) : h('p', { class: 'empty' }, t(working.value ? 'loading' : 'empty'))),
          next.value ? button(t('more'), () => act(more), { class: 'more' }) : null,
        ]),
      ]),
    ]);
  },
}).mount('#app');
