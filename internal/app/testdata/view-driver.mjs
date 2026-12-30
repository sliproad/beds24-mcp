// Drives a real browser through the connector's view, for TestViewInABrowser
// (view_browser_test.go). It is run as:
//
//   node view-driver.mjs <path to Chrome> <address of the test server> <plan.json> [folder for screenshots]
//
// and prints one JSON report on standard output.
//
// Why a real browser, and why this way: the view only acts on a real press of
// a button (it checks event.isTrusted), so a script inside the page cannot
// test it. A browser's remote-debugging protocol can make real input. This
// file speaks that protocol directly over Node's built-in WebSocket, so the
// test needs Chrome and Node.js and no package from anywhere.
//
// The plan is a list of scenes. A scene opens the stand-in app (view-host.html)
// with a query string and then runs steps:
//
//   { "wait": "css selector" }                 until the view has such an element
//   { "waitText": "some words" }               until the view shows them
//   { "click": "css selector", "text": "…" }   press the first such element showing that text
//   { "run": "javascript" }                    evaluate inside the view
//   { "snap": "name" }                         record what the view shows, under that name
//   { "shot": "name" }                         save a screenshot, if a folder was given

import { spawn } from "node:child_process";
import { mkdtemp, mkdir, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";

const [chromePath, baseURL, planPath, shotsDir] = process.argv.slice(2);
const plan = JSON.parse(await readFile(planPath, "utf8"));
const STEP_TIMEOUT_MS = 15000;

// --- start the browser -------------------------------------------------------

const profile = await mkdtemp(join(tmpdir(), "view-test-"));
const chrome = spawn(chromePath, [
  "--headless=new",
  "--remote-debugging-port=0", // any free port; Chrome says which on stderr
  "--user-data-dir=" + profile,
  "--no-first-run",
  "--no-default-browser-check",
  "--disable-extensions",
  "--hide-scrollbars",
  "about:blank",
], { stdio: ["ignore", "ignore", "pipe"] });

const endpoint = await new Promise((resolve, reject) => {
  let seen = "";
  const giveUp = setTimeout(() => reject(new Error("Chrome did not start:\n" + seen)), 30000);
  chrome.stderr.on("data", (chunk) => {
    seen += chunk;
    const match = /DevTools listening on (ws:\/\/\S+)/.exec(seen);
    if (match) { clearTimeout(giveUp); resolve(match[1]); }
  });
  chrome.on("exit", (code) => reject(new Error("Chrome exited with code " + code + ":\n" + seen)));
});

// --- the debugging protocol: numbered commands, answers and events -----------

const socket = new WebSocket(endpoint);
await new Promise((resolve, reject) => { socket.onopen = resolve; socket.onerror = () => reject(new Error("cannot reach Chrome")); });

let nextId = 1;
const waiting = new Map();
const listeners = [];
socket.onmessage = (event) => {
  const message = JSON.parse(event.data);
  if (message.id && waiting.has(message.id)) {
    const { resolve, reject } = waiting.get(message.id);
    waiting.delete(message.id);
    if (message.error) reject(new Error(message.error.message));
    else resolve(message.result);
    return;
  }
  for (const listener of listeners) listener(message);
};
function command(method, params, sessionId) {
  return new Promise((resolve, reject) => {
    const id = nextId++;
    waiting.set(id, { resolve, reject });
    socket.send(JSON.stringify({ id, method, params: params || {}, sessionId }));
  });
}

const { targetId } = await command("Target.createTarget", { url: "about:blank" });
const { sessionId } = await command("Target.attachToTarget", { targetId, flatten: true });
const page = (method, params) => command(method, params, sessionId);
await page("Page.enable");
await page("Runtime.enable");
await page("Log.enable");

// Anything that goes wrong inside the page: an exception, or the browser
// refusing something because of the page's content security policy.
let problems = [];
listeners.push((message) => {
  if (message.sessionId !== sessionId) return;
  if (message.method === "Runtime.exceptionThrown") {
    const details = message.params.exceptionDetails;
    problems.push("exception: " + ((details.exception && details.exception.description) || details.text));
  }
  if (message.method === "Log.entryAdded" && (message.params.entry.level === "error" || message.params.entry.source === "security")) {
    problems.push(message.params.entry.source + ": " + message.params.entry.text);
  }
});

async function evaluate(expression) {
  const { result, exceptionDetails } = await page("Runtime.evaluate", { expression, awaitPromise: true, returnByValue: true });
  if (exceptionDetails) throw new Error("in the page: " + ((exceptionDetails.exception && exceptionDetails.exception.description) || exceptionDetails.text));
  return result.value;
}

// inView evaluates an expression with `doc` and `win` standing for the view's
// own document and window. The stand-in app and the view come from the same
// test server, so the outer page may look inside the frame.
function inView(expression) {
  return evaluate(`(() => { const frame = document.getElementById("view"); const doc = frame.contentDocument; const win = frame.contentWindow; return (${expression}); })()`);
}

async function until(description, check) {
  const deadline = Date.now() + STEP_TIMEOUT_MS;
  for (;;) {
    const value = await check().catch(() => undefined);
    if (value) return value;
    if (Date.now() > deadline) {
      const shown = await inView("doc.body ? doc.body.innerText : ''").catch(() => "(the view could not be read)");
      throw new Error("timed out waiting for " + description + ". The view shows:\n" + shown);
    }
    await new Promise((resolve) => setTimeout(resolve, 50));
  }
}

// --- run the plan --------------------------------------------------------------

const report = { scenes: {} };
if (shotsDir) await mkdir(shotsDir, { recursive: true });

try {
  for (const scene of plan.scenes) {
    problems = [];
    const outcome = { snaps: {}, problems };
    report.scenes[scene.name] = outcome;
    try {
      const width = scene.viewport || 900;
      await page("Emulation.setDeviceMetricsOverride", { width, height: 900, deviceScaleFactor: 2, mobile: false });
      await page("Emulation.setEmulatedMedia", { features: [{ name: "prefers-color-scheme", value: scene.dark ? "dark" : "light" }] });
      const loaded = new Promise((resolve) => {
        const listener = (message) => {
          if (message.sessionId === sessionId && message.method === "Page.loadEventFired") {
            listeners.splice(listeners.indexOf(listener), 1);
            resolve();
          }
        };
        listeners.push(listener);
      });
      await page("Page.navigate", { url: baseURL + "/host.html?" + new URLSearchParams(scene.query).toString() });
      await loaded;

      for (const step of scene.steps) {
        if (step.wait) {
          await until("an element matching " + step.wait, () => inView(`Boolean(doc.querySelector(${JSON.stringify(step.wait)}))`));
        } else if (step.waitText) {
          await until("the words “" + step.waitText + "”", () => inView(`doc.body.innerText.includes(${JSON.stringify(step.waitText)})`));
        } else if (step.click) {
          // Find the element, bring it into view, and press the mouse on its
          // middle: a real press, which the view accepts.
          const locate = () => inView(`(() => {
            const wanted = ${JSON.stringify(step.text || "")};
            const target = [...doc.querySelectorAll(${JSON.stringify(step.click)})].find((node) => !node.disabled && node.textContent.includes(wanted));
            if (!target) return null;
            // The frame grows a moment after the view does. Until it has,
            // the view scrolls inside the frame, and whatever is pressed now
            // will have moved by the time the press arrives.
            if (doc.documentElement.scrollHeight > win.innerHeight + 1) return null;
            target.scrollIntoView({ block: "nearest", inline: "center" });
            const outer = frame.getBoundingClientRect();
            const inner = target.getBoundingClientRect();
            return { x: Math.round(outer.left + inner.left + inner.width / 2), y: Math.round(outer.top + inner.top + inner.height / 2) };
          })()`);
          // Press only once the element has stopped moving: found in the
          // same place twice, a moment apart.
          const point = await until("something to press matching " + step.click + (step.text ? " with the text “" + step.text + "”" : ""), async () => {
            const first = await locate();
            if (!first) return null;
            await new Promise((resolve) => setTimeout(resolve, 80));
            const second = await locate();
            return second && second.x === first.x && second.y === first.y ? second : null;
          });
          await page("Input.dispatchMouseEvent", { type: "mouseMoved", x: point.x, y: point.y });
          await page("Input.dispatchMouseEvent", { type: "mousePressed", x: point.x, y: point.y, button: "left", clickCount: 1 });
          await page("Input.dispatchMouseEvent", { type: "mouseReleased", x: point.x, y: point.y, button: "left", clickCount: 1 });
        } else if (step.run) {
          await inView(`(${step.run}, true)`);
        } else if (step.snap) {
          outcome.snaps[step.snap] = await inView(`({
            text: doc.body.innerText,
            buttons: [...doc.querySelectorAll("button")].map((button) => button.textContent + (button.disabled ? " (disabled)" : "")),
            stays: [...doc.querySelectorAll(".stay")].map((stay) => ({ label: stay.getAttribute("aria-label"), column: stay.style.gridColumn, row: stay.style.gridRow, pressed: stay.getAttribute("aria-pressed"), classes: stay.className })),
            rooms: [...doc.querySelectorAll(".room .name")].map((room) => room.textContent),
            days: [...doc.querySelectorAll(".grid .day")].map((day) => day.innerText.replace(/\\s+/g, " ").trim()),
            strip: [...doc.querySelectorAll(".strip .cell")].map((cell) => cell.className.replace("cell ", "") + " " + cell.querySelector(".dom").textContent),
            focus: doc.activeElement ? (doc.activeElement.className || doc.activeElement.tagName) + " " + (doc.activeElement.textContent || "").slice(0, 40) : "",
            theme: doc.documentElement.getAttribute("data-theme"),
            background: win.getComputedStyle(doc.body).backgroundColor,
            font: win.getComputedStyle(doc.body).fontFamily,
            frameHeight: Math.round(frame.getBoundingClientRect().height),
            contentHeight: Math.round(doc.documentElement.scrollHeight),
            contentWidth: Math.round(doc.documentElement.scrollWidth),
            frameWidth: Math.round(frame.getBoundingClientRect().width),
          })`);
        } else if (step.shot && shotsDir) {
          // Give the frame a moment to take the height the view reported.
          await new Promise((resolve) => setTimeout(resolve, 250));
          const box = await evaluate(`(() => { const r = document.getElementById("frame").getBoundingClientRect(); return { x: Math.max(0, r.left - 12), y: Math.max(0, r.top + window.scrollY - 12), width: r.width + 24, height: r.height + 24 }; })()`);
          const { data } = await page("Page.captureScreenshot", { format: "png", captureBeyondViewport: true, clip: Object.assign({ scale: 1 }, box) });
          await writeFile(join(shotsDir, step.shot + ".png"), Buffer.from(data, "base64"));
        }
      }
      outcome.messages = await evaluate("window.hostLog");
    } catch (error) {
      // Stop at the first scene that fails. What comes after would mostly
      // fail for the same reason, a quarter of a minute at a time.
      outcome.failed = String(error.message || error);
      outcome.messages = await evaluate("window.hostLog").catch(() => []);
      break;
    }
  }
} finally {
  socket.close();
  chrome.kill();
  await new Promise((resolve) => chrome.once("exit", resolve));
  await rm(profile, { recursive: true, force: true }).catch(() => {});
}

process.stdout.write(JSON.stringify(report));
