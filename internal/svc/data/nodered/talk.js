// Signs in to Node-RED with the local login, as a test. With "mqtt" it also puts
// the broker of this server into the flows, once. The input is {user, password, mqtt}.
const fs = require("fs");
const url = "http://127.0.0.1:1880/editor";
const mark = "/var/lib/node-red/.orchestration-mqtt";
const broker = "0c8e57a7b0c4e001", tls = "0c8e57a7b0c4e002", tab = "0c8e57a7b0c4e003", note = "0c8e57a7b0c4e004";

async function call(path, token, body, more) {
    const r = await fetch(url + path, { method: body ? "POST" : "GET", headers: { "Content-Type": "application/json", "Node-RED-API-Version": "v2", ...(token && { Authorization: "Bearer " + token }), ...more }, body: body && JSON.stringify(body) });
    const text = await r.text();
    if (!r.ok) {
        const e = new Error(`${path} answers with ${r.status}: ${text.slice(0, 200)}`);
        e.status = r.status;
        throw e;
    }
    return text ? JSON.parse(text) : null;
}

const sleep = ms => new Promise(f => setTimeout(f, ms));

async function main() {
    const input = JSON.parse(fs.readFileSync(0, "utf8"));
    let token;
    for (let i = 0; !token; i++) {
        try {
            token = (await call("/auth/token", null, { client_id: "node-red-admin", grant_type: "password", scope: "*", username: input.user, password: input.password })).access_token;
        } catch (e) {
            if (e.status === 401 || e.status === 403) {
                throw new Error("Node-RED refuses the local login");
            }
            if (e.status === 429) {
                throw new Error("Node-RED refuses the local login for some minutes, because of too many wrong passwords");
            }
            if (i >= 60) {
                throw new Error("Node-RED does not answer: " + e.message);
            }
            await sleep(1000);
        }
    }
    try {
        const { flows, rev } = await call("/flows", token);
        if (input.mqtt && !fs.existsSync(mark) && !flows.some(n => n.id === broker)) {
            const add = [
                { id: tls, type: "tls-config", name: "Certificate of this server", cert: "", key: "", ca: "", certname: "", keyname: "", caname: "", servername: "", verifyservercert: true, alpnprotocol: "" },
                { id: broker, type: "mqtt-broker", name: "MQTT broker of the server", broker: "${MQTT_HOST}", port: "${MQTT_PORT}", tls, clientid: "", autoConnect: true, usetls: true, protocolVersion: "4", keepalive: "60", cleansession: true, autoUnsubscribe: true,
                    birthTopic: "", birthQos: "0", birthPayload: "", birthMsg: {}, closeTopic: "", closeQos: "0", closePayload: "", closeMsg: {}, willTopic: "", willQos: "0", willPayload: "", willMsg: {}, userProps: "", sessionExpiry: "",
                    credentials: { user: "${MQTT_USER}", password: "${MQTT_PASSWORD}" } },
            ];
            if (!flows.some(n => n.type === "tab")) {
                add.push({ id: tab, type: "tab", label: "Flow 1", disabled: false, info: "" },
                    { id: note, type: "comment", z: tab, name: "Drag \"mqtt in\" here and choose \"MQTT broker of the server\"", info: "The broker and its password are filled in already. The topic `#` shows every message.", x: 280, y: 60, wires: [] });
            }
            await call("/flows", token, { flows: [...flows, ...add], rev }, { "Node-RED-Deployment-Type": "nodes" });
            fs.writeFileSync(mark, "");
        }
    } finally {
        await call("/auth/revoke", token, { token }).catch(() => {});
    }
}

main().catch(e => { console.log("FAILED " + e.message); process.exit(1); });
