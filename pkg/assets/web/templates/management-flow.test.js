const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const test = require('node:test');
const vm = require('node:vm');

function loadApp(template, app, overrides = {}) {
    const html = fs.readFileSync(path.join(__dirname, template + '.html'), 'utf8');
    const scripts = Array.from(html.matchAll(/<script>([\s\S]*?)<\/script>/g));
    const script = scripts.find(([, source]) => source.includes('function ' + app + '('))[1]
        .replace('{{if .Desktop}}true{{else}}false{{end}}', 'true')
        .replace('{{if .DesktopPort}}{{.DesktopPort}}{{else}}0{{end}}', '45678');
    const context = {
        URL,
        URLSearchParams,
        FormData,
        localStorage: { getItem: () => 'test-token' },
        location: new URL('http://wails.localhost/'),
        ...overrides
    };
    return vm.runInNewContext(script + '\n' + app + '()', context);
}

test('returning home preserves both terminal frame URLs and queued SSH launches', () => {
    const sent = [];
    const child = { postMessage: (message, origin) => sent.push([message.serverId, origin]) };
    const app = loadApp('index', 'app', { document: { getElementById: () => ({ contentWindow: child }) } });
    app.openWebTerminal({ id: 3 });
    app.openTerminalFull({ id: 4, name: 'one' });
    app.openTerminalFull({ id: 5, name: 'two' });
    assert.equal(sent.length, 0);
    const local = app.localTerminalUrl;
    const web = app.webTerminalUrl;
    app.showHome();
    assert.equal(app.activeTab, 'servers');
    assert.equal(app.pageTitle, '服务器管理');
    assert.equal(app.localTerminalUrl, local);
    assert.equal(app.webTerminalUrl, web);

    const ready = { data: { type: 'local-terminal-ready' }, source: child };
    app.onLocalTerminalReady({ ...ready, origin: 'http://other.test' });
    assert.equal(sent.length, 0);
    app.onLocalTerminalReady({ ...ready, origin: 'http://127.0.0.1:45678' });
    assert.deepEqual(sent, [[5, 'http://127.0.0.1:45678']]);
    app.openLocalTerminal();
    assert.equal(app.pageUrl, local);
    app.returnWebTerminal();
    assert.equal(app.pageUrl, web);
});

test('server copy creates a new entry and retains its draft on failure', async () => {
    const source = {
        id: 8, name: 'gateway', ip: 'example.test', port: 2222,
        os_type: 'windows', server_type: 'proxy', ssh_key: 'test-key',
        jump_enabled: true, jump_server_id: 2, proxy_enabled: true, proxy_host: 'proxy.test',
        proxy_type: 'http', proxy_port: 8080
    };
    const attempts = [];
    const alerts = [];
    const app = loadApp('index', 'app', {
        alert: message => alerts.push(message),
        fetch: async (url, opts) => {
            if (url.endsWith('/full')) return { ok: true, json: async () => source };
            attempts.push({ url, method: opts.method, body: JSON.parse(opts.body) });
            return attempts.length === 1
                ? { ok: false, json: async () => ({ error: 'try again' }) }
                : { ok: true, json: async () => ({ id: 9 }) };
        }
    });
    app.loadServers = async () => {};
    await app.openServerForm(source, true);
    assert.equal(app.newServer.name, 'gateway (副本)');
    assert.equal(app.editingServer, null);
    await app.saveServer();
    assert.equal(app.showAddServerModal, true);
    assert.match(alerts[0], /try again/);
    await app.saveServer();
    assert.equal(app.showAddServerModal, false);
    for (const { url, method, body } of attempts) {
        assert.equal(url, '/api/servers');
        assert.equal(method, 'POST');
        assert.equal(body.id, undefined);
        for (const key of ['os_type', 'server_type', 'ssh_key', 'jump_server_id', 'proxy_type', 'proxy_port']) {
            assert.equal(body[key], source[key]);
        }
    }
    app.openAddServer();
    assert.equal(app.newServer.name, '');
    assert.equal(app.newServer.os_type, 'linux');
});

test('drag upload sends each local file once and reports partial failure', async () => {
    const uploads = [];
    const notices = [];
    const app = loadApp('files', 'filesApp', {
        fetch: async (url, options) => {
            uploads.push([url, options.body.get('file').name, options.body.get('path')]);
            return uploads.length === 1
                ? { ok: true }
                : { ok: false, json: async () => ({ error: 'permission denied' }) };
        }
    });
    app.currentPath = '/nested dir';
    app.showToast = (message, type) => notices.push([message, type]);
    app.loadFiles = () => {};
    app.loadDirectories = () => {};
    await app.handleDrop({
        dataTransfer: { files: [new File(['one'], 'one.txt'), new File(['two'], 'two.txt')] }
    });
    assert.deepEqual(uploads, [
        ['/api/local-files/upload', 'one.txt', '/nested dir'],
        ['/api/local-files/upload', 'two.txt', '/nested dir']
    ]);
    assert.match(notices[0][0], /1\/2.*two.txt.*permission denied/);
    assert.equal(notices[0][1], 'error');
});

test('web terminal upload sends container directory or full SSH file path', () => {
    const uploads = [];
    class XHR {
        upload = {};
        open(method, url) { this.url = url; }
        setRequestHeader(name, value) { assert.equal(value, 'Bearer page-token'); }
        send(body) { uploads.push([this.url, body.get('path'), body.get('server_id')]); }
    }
    const app = loadApp('terminal', 'terminalApp', { XMLHttpRequest: XHR });
    app.token = 'page-token';
    app.getCurrentPath = () => '/data/';
    const server = { id: 2 };
    const input = { target: { files: [new File(['payload'], 'a file')] } };
    app.getActiveTab = () => ({ type: 'container', server, container: { id: 'abc' } });
    app.handleFileUpload(input);
    app.getActiveTab = () => ({ type: 'ssh', server });
    app.handleFileUpload(input);
    assert.deepEqual(uploads, [
        ['/api/container-files/abc/upload', '/data/', '2'],
        ['/api/files/2/upload', '/data/a file', null]
    ]);
});

test('download sends page credentials and reports HTTP errors without saving a file', async () => {
    const code = fs.readFileSync(path.join(__dirname, '../static/js/file-download.js'), 'utf8');
    const url = '/api/files/2/download?path=%2Fdata%2Freport';
    const download = vm.runInNewContext(code + '\ndownloadManagedFile', {
        fetch: async (request, options) => {
            assert.equal(request, url);
            assert.equal(options.headers.Authorization, 'Bearer page-token');
            return { ok: false, status: 502, json: async () => ({ error: 'remote file missing' }) };
        },
        document: { createElement: () => assert.fail('must not save an error response') }
    });
    await assert.rejects(download(url, 'page-token', 'report'), /remote file missing/);
});

test('a delayed file list cannot replace the active server files', async () => {
    const requests = [];
    const app = loadApp('terminal', 'terminalApp', {
        fetch: url => new Promise(resolve => requests.push({ url, resolve }))
    });
    app.tabs = [
        { id: 'one', server: { id: 1 }, currentPath: '/' },
        { id: 'two', server: { id: 2 }, currentPath: '/' }
    ];
    app.activeTabId = 'one';
    const abandoned = app.loadFiles('/data');
    app.activeTabId = 'two';
    const active = app.loadFiles('/app');

    requests[1].resolve({ ok: true, json: async () => ({ path: '/app', files: [{ name: 'two.txt' }] }) });
    await active;
    requests[0].resolve({ ok: true, json: async () => ({ path: '/data', files: [{ name: 'one.txt' }] }) });
    await abandoned;

    assert.equal(app.files[0].name, 'two.txt');
    assert.equal(app.tabs[0].currentPath, '/');
    assert.equal(app.tabs[1].currentPath, '/app');
});
