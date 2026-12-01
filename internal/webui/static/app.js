"use strict";

const byID = (id) => document.getElementById(id);
const form = byID("task-form");
const submit = byID("submit");
const team = byID("team");
const prompt = byID("prompt");
const historyTeam = byID("history-team");
let jobs = [];
let submitting = false;
let submission;
let cursor = "";
let historyRequest = 0;
let jobsRequest = 0;
const pendingCancellations = new Set();
const cancellable = new Set(["queued", "waiting", "running"]);
const writeJobHeaders = {"Content-Type": "application/json", "X-Hufu-Request": "web"};

async function request(path, init) {
  const response = await fetch(path, init);
  const data = await response.json();
  if (!response.ok) throw new Error(data.error || `Request failed (${response.status})`);
  return data;
}

function element(tag, content) {
  const node = document.createElement(tag);
  if (content !== undefined) node.textContent = content;
  return node;
}

function action(label, handler) {
  const button = element("button", label);
  button.type = "button";
  button.addEventListener("click", async () => {
    button.disabled = true;
    try { await handler(); }
    finally { button.disabled = false; }
  });
  return button;
}

function disableSubmit() {
  const paused = jobs.some((job) => job.state === "interrupted" && !job.acknowledged);
  submit.disabled = submitting || !team.value || paused;
  byID("queue-paused").hidden = !paused;
}

function date(value) {
  return value ? new Date(value).toLocaleString() : "";
}

function newTaskID() {
  // getRandomValues is available when accessing a private HTTP listener by IP.
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, "0")).join("");
  return [hex.slice(0, 8), hex.slice(8, 12), hex.slice(12, 16), hex.slice(16, 20), hex.slice(20)].join("-");
}

function apiResults(operation, params) {
  return request(`/api/results?${new URLSearchParams({operation, ...params})}`);
}

function renderRows(target, rows) {
  if (!rows?.length) target.append(element("p", "No saved results."));
  for (const row of rows || []) {
    const article = element("article");
    article.append(element("h3", [row.team, row.status, date(row.completed_at)].filter(Boolean).join(" · ")));
    article.append(element("p", row.original_prompt || row.description || "Original request unavailable"));
    if (row.summary) article.append(element("p", row.summary));
    const detail = element("div");
    const load = (label, operation, params, render) => action(label, async () => {
      detail.replaceChildren(element("p", "Loading…"));
      try { detail.replaceChildren(render(await apiResults(operation, params))); }
      catch (error) { detail.replaceChildren(element("p", error.message)); }
    });
    const params = {id: row.result_id, team: row.team || ""};
    article.append(load("Result", "show", params, (data) => {
      const full = data.results?.[0];
      return element("pre", full?.output || full?.summary || "No saved response.");
    }));
    if (row.kind === "run_response") {
      article.append(load("Report", "report", params, (data) => element("pre", data.report_markdown || "No saved report.")));
      if (row.invocation_id) {
        article.append(load("Subtasks", "invocation", {id: row.invocation_id, team: params.team}, (data) => {
          const tasks = element("div");
          renderRows(tasks, data.results?.filter((result) => result.kind !== "run_response" && result.run_id === row.run_id));
          return tasks;
        }));
      }
    }
    article.append(detail);
    target.append(article);
  }
}

async function cancelJob(id) {
  if (pendingCancellations.has(id)) return;
  pendingCancellations.add(id);
  const message = byID("cancel-message");
  message.textContent = "";
  try {
    await request(`/api/jobs/${encodeURIComponent(id)}/cancel`, {
      method: "POST", headers: writeJobHeaders, body: "{}",
    });
    await refreshJobs();
  } catch (error) {
    message.textContent = error.message;
  } finally {
    pendingCancellations.delete(id);
    const button = byID(`cancel-${id}`);
    if (button) button.disabled = false;
  }
}

function renderJobs() {
  const target = byID("jobs");
  const open = new Set(Array.from(target.querySelectorAll("details[open]"), (node) => node.parentElement.id));
  target.replaceChildren();
  if (!jobs.length) target.append(element("p", "No tasks submitted from Web yet."));
  for (const job of jobs) {
    const article = element("article");
    article.id = `job-${job.id}`;
    const state = job.state === "waiting" && job.not_before
      ? `waiting (until ${date(job.not_before)})`
      : job.state;
    const link = element("a", job.team);
    link.href = `#${article.id}`;
    const status = element("span", state);
    status.className = "job-state";
    const heading = element("h3");
    heading.append(link, status);
    const metadata = [job.outcome && `Outcome: ${job.outcome}`, date(job.started_at || job.created_at)];
    const line = metadata.filter(Boolean).join(" · ");
    article.append(heading);
    if (line) article.append(element("p", line));
    article.append(element("p", job.prompt));
    if (job.progress) article.append(element("p", job.progress));
    if (cancellable.has(job.state)) {
      const cancel = action("Cancel", () => cancelJob(job.id));
      cancel.id = `cancel-${job.id}`;
      cancel.disabled = pendingCancellations.has(job.id);
      article.append(cancel);
    }
    if (job.result) {
      const details = element("details");
      details.open = open.has(article.id) || location.hash === link.hash;
      details.append(element("summary", "Response"), element("pre", job.result));
      article.append(details);
    }
    if (job.invocation_id && job.state !== "running") {
      const detail = element("div");
      article.append(action("Saved results", async () => {
        detail.replaceChildren(element("p", "Loading…"));
        try {
          const data = await apiResults("invocation", {id: job.invocation_id, team: job.team});
          detail.replaceChildren();
          renderRows(detail, data.results);
        } catch (error) { detail.replaceChildren(element("p", error.message)); }
      }), detail);
    }
    target.append(article);
  }
}

async function refreshJobs() {
  const requestID = ++jobsRequest;
  try {
    const next = await request("/api/jobs");
    if (requestID !== jobsRequest) return;
    byID("job-message").textContent = "";
    if (JSON.stringify(next) !== JSON.stringify(jobs) || !byID("jobs").hasChildNodes()) {
      jobs = next;
      renderJobs();
    }
    disableSubmit();
  } catch (error) {
    if (requestID === jobsRequest) byID("job-message").textContent = error.message;
  }
}

async function refreshHistory(append = false) {
  const requestID = ++historyRequest;
  const target = byID("results");
  const message = byID("history-message");
  const more = byID("more");
  more.hidden = true;
  message.textContent = "Loading…";
  if (!append) target.replaceChildren();
  try {
    const data = await apiResults(byID("history-kind").value, {team: historyTeam.value, cursor: append ? cursor : ""});
    if (requestID !== historyRequest) return;
    cursor = data.next_cursor || "";
    more.hidden = !cursor;
    for (const row of data.results || []) {
      if (row.team && !Array.from(historyTeam.options).some((option) => option.value === row.team)) {
        historyTeam.add(new Option(row.team, row.team));
      }
    }
    renderRows(target, data.results);
    message.textContent = "";
  } catch (error) {
    if (requestID === historyRequest) message.textContent = error.message;
  }
}

form.addEventListener("submit", async (event) => {
  event.preventDefault();
  if (submit.disabled) return;
  const message = byID("submit-message");
  submitting = true;
  disableSubmit();
  try {
    const text = prompt.value.trim();
    if (!submission || submission.team !== team.value || submission.prompt !== text) {
      submission = {id: newTaskID(), team: team.value, prompt: text};
    }
    const job = await request("/api/jobs", {
      method: "POST",
      headers: writeJobHeaders,
      body: JSON.stringify(submission),
    });
    submission = undefined;
    form.reset();
    message.textContent = "Task submitted.";
    await refreshJobs();
    location.hash = `job-${job.id}`;
  } catch (error) { message.textContent = error.message; }
  finally {
    submitting = false;
    disableSubmit();
  }
});

historyTeam.addEventListener("change", () => refreshHistory());
byID("history-kind").addEventListener("change", () => refreshHistory());
team.addEventListener("change", disableSubmit);
byID("refresh").addEventListener("click", () => refreshHistory());
byID("more").addEventListener("click", () => refreshHistory(true));

async function start() {
  try {
    for (const name of await request("/api/teams")) {
      team.add(new Option(name, name));
      if (!Array.from(historyTeam.options).some((option) => option.value === name)) {
        historyTeam.add(new Option(name, name));
      }
    }
    if (!team.options.length) byID("submit-message").textContent = "No teams discovered in this project.";
  } catch (error) { byID("submit-message").textContent = error.message; }
  disableSubmit();
}
async function poll() {
  await refreshJobs();
  setTimeout(poll, 2500);
}
start();
poll();
refreshHistory();
