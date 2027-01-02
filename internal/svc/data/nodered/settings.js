// Written by the orchestration server and replaced with each change. Own settings
// belong into own-settings.js beside this file.
const fs = require("fs");
const crypto = require("crypto");
const { execFile } = require("child_process");

const dir = "/etc/node-red/";
const local = JSON.parse(fs.readFileSync(dir + "local.json", "utf8"));
const permissions = { Viewer: "read", Editor: "*" };

// ask runs orch-signin. It answers with a person, with null, or fails while the
// LDAP server is down.
function ask(args, input) {
    return new Promise((resolve, reject) => {
        const p = execFile("/usr/local/bin/orch-signin", [dir + "people.json", ...args], { timeout: 20000 }, (err, out) => {
            if (!err) {
                resolve(JSON.parse(out));
            } else if (err.code === 1) {
                resolve(null);
            } else {
                reject(err);
            }
        });
        p.stdin.on("error", () => {});
        p.stdin.end(input ? JSON.stringify(input) : "");
    });
}

// Node-RED's own sessions keep the permissions that they began with. Ours only name
// the person, and the permissions are those that the person has right now.
const days = 7;
const key = name => crypto.createHmac("sha256", fs.readFileSync(dir + "secret")).update(name === local.user ? local.hash : "ldap").digest();
const sign = (name, body) => crypto.createHmac("sha256", key(name)).update(body).digest();

function session(name) {
    const body = Buffer.from(JSON.stringify({ name, until: Date.now() + days * 86400000, id: crypto.randomBytes(16).toString("hex") })).toString("base64url");
    return body + "." + sign(name, body).toString("base64url");
}

const known = new Map(); // name -> { at, user }

async function users(name) {
    if (name === local.user) {
        return { username: local.user, permissions: "*" };
    }
    const k = known.get(name);
    if (k && Date.now() - k.at < 60000) {
        return k.user;
    }
    let user = null;
    try {
        const p = await ask(["find", String(name)]);
        user = p && { username: p.user, permissions: permissions[p.profile] };
    } catch (e) {
        user = k ? k.user : null; // the directory is down: whoever is in stays in
    }
    known.set(name, { at: Date.now(), user });
    return user;
}

async function tokens(token) {
    const [body, sum] = String(token).split(".");
    try {
        const t = JSON.parse(Buffer.from(body, "base64url").toString());
        const want = sign(t.name, body), got = Buffer.from(sum, "base64url");
        if (got.length === want.length && crypto.timingSafeEqual(got, want) && t.until > Date.now()) {
            return await users(t.name);
        }
    } catch (e) {
        // not one of ours
    }
    return null;
}

async function authenticate(name, password) {
    if (typeof name !== "string" || typeof password !== "string") {
        return null;
    }
    if (name === local.user) {
        const got = crypto.scryptSync(password, Buffer.from(local.salt, "hex"), 32);
        return crypto.timingSafeEqual(got, Buffer.from(local.hash, "hex")) ? { username: name, permissions: "*", token: session(name) } : null;
    }
    try {
        const p = await ask(["check"], { user: name, password });
        if (!p) {
            return null;
        }
        const user = { username: p.user, permissions: permissions[p.profile] };
        known.set(p.user, { at: Date.now(), user });
        return { ...user, token: session(p.user) };
    } catch (e) {
        console.error("The sign-in of " + JSON.stringify(name) + " failed: the LDAP server does not answer");
        return null;
    }
}

let own = {};
try {
    own = require(dir + "own-settings.js");
} catch (e) {
    console.error("own-settings.js can't be used: " + e);
}

module.exports = {
    flowFilePretty: true,
    // Values of the flows outlive a restart.
    contextStorage: { default: { module: "localfilesystem" } },
    diagnostics: { enabled: true, ui: true },
    runtimeState: { enabled: false, ui: false },
    logging: { console: { level: "info", metrics: false, audit: false } },
    exportGlobalContextKeys: false,
    ...own,
    editorTheme: { page: { title: "Node-RED" }, ...own.editorTheme, projects: { enabled: false } },
    telemetry: { enabled: false, updateNotification: false },
    flowFile: "flows.json",
    credentialSecret: fs.readFileSync(dir + "secret", "utf8").trim(),
    uiHost: "127.0.0.1",
    uiPort: 1880,
    httpAdminRoot: "/editor",
    httpNodeRoot: "/",
    adminAuth: { type: "credentials", users, authenticate, tokens },
};
