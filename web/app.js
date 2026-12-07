(() => {
  "use strict";

  const encoder = new TextEncoder();
  const signedHeaders = "host;x-amz-content-sha256;x-amz-date";
  const emptyPayloadHash = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
  const state = { accessKey: "", secretKey: "", region: "", bucket: "" };

  const loginPanel = document.querySelector("#login-panel");
  const consolePanel = document.querySelector("#console-panel");
  const loginForm = document.querySelector("#login-form");
  const loginStatus = document.querySelector("#login-status");
  const appStatus = document.querySelector("#app-status");
  const bucketList = document.querySelector("#bucket-list");
  const objectsPanel = document.querySelector("#objects-panel");
  const objectList = document.querySelector("#object-list");

  function setStatus(element, message, kind = "") {
    element.textContent = message;
    element.dataset.kind = kind;
  }

  function hex(bytes) {
    return Array.from(new Uint8Array(bytes), (byte) => byte.toString(16).padStart(2, "0")).join("");
  }

  async function sha256Hex(value) {
    return hex(await crypto.subtle.digest("SHA-256", value));
  }

  async function hmac(key, value) {
    const cryptoKey = await crypto.subtle.importKey(
      "raw",
      key,
      { name: "HMAC", hash: "SHA-256" },
      false,
      ["sign"],
    );
    return new Uint8Array(await crypto.subtle.sign("HMAC", cryptoKey, encoder.encode(value)));
  }

  async function signingKey(secret, date, region) {
    const dateKey = await hmac(encoder.encode(`AWS4${secret}`), date);
    const regionKey = await hmac(dateKey, region);
    const serviceKey = await hmac(regionKey, "s3");
    return hmac(serviceKey, "aws4_request");
  }

  function awsEncode(value) {
    return encodeURIComponent(value)
      .replace(/[!'()*]/g, (char) => `%${char.charCodeAt(0).toString(16).toUpperCase()}`)
      .replace(/%[0-9a-f]{2}/g, (escape) => escape.toUpperCase());
  }

  function canonicalQuery(pairs) {
    const encoded = pairs.map(([key, value]) => [awsEncode(key), awsEncode(value)]);
    encoded.sort(([keyA, valueA], [keyB, valueB]) => {
      if (keyA !== keyB) {
        return keyA < keyB ? -1 : 1;
      }
      return valueA === valueB ? 0 : valueA < valueB ? -1 : 1;
    });
    return encoded
      .map(([key, value]) => `${key}=${value}`)
      .join("&");
  }

  function bucketPath(bucket) {
    return `/${awsEncode(bucket)}`;
  }

  function objectPath(bucket, key) {
    return `${bucketPath(bucket)}/${key.split("/").map(awsEncode).join("/")}`;
  }

  async function signedRequest(method, path, queryPairs = [], body = null, contentType = "") {
    if (!state.accessKey || !state.secretKey) {
      throw new Error("Sign in before making requests.");
    }
    const date = new Date().toISOString().replace(/[:-]|\.\d{3}/g, "");
    const dateStamp = date.slice(0, 8);
    const payloadHash = body === null ? emptyPayloadHash : "UNSIGNED-PAYLOAD";
    const query = canonicalQuery(queryPairs);
    const canonicalHeaders = [
      `host:${location.host}`,
      `x-amz-content-sha256:${payloadHash}`,
      `x-amz-date:${date}`,
      "",
    ].join("\n");
    const scope = `${dateStamp}/${state.region}/s3/aws4_request`;
    const canonicalRequest = [
      method,
      path,
      query,
      canonicalHeaders,
      signedHeaders,
      payloadHash,
    ].join("\n");
    const requestHash = await sha256Hex(encoder.encode(canonicalRequest));
    const stringToSign = `AWS4-HMAC-SHA256\n${date}\n${scope}\n${requestHash}`;
    const key = await signingKey(state.secretKey, dateStamp, state.region);
    const signature = hex(await hmac(key, stringToSign));
    const headers = {
      "X-Amz-Date": date,
      "X-Amz-Content-Sha256": payloadHash,
      Authorization: `AWS4-HMAC-SHA256 Credential=${state.accessKey}/${scope}, SignedHeaders=${signedHeaders}, Signature=${signature}`,
    };
    if (contentType) {
      headers["Content-Type"] = contentType;
    }

    const url = `${location.origin}${path}${query ? `?${query}` : ""}`;
    const response = await fetch(url, { method, headers, body: body === null ? undefined : body });
    if (!response.ok) {
      throw new Error(await responseError(response));
    }
    return response;
  }

  async function responseError(response) {
    const body = await response.text();
    try {
      const document = new DOMParser().parseFromString(body, "application/xml");
      const code = document.getElementsByTagNameNS("*", "Code")[0]?.textContent;
      const message = document.getElementsByTagNameNS("*", "Message")[0]?.textContent;
      if (code || message) {
        return [code, message].filter(Boolean).join(": ");
      }
    } catch {
      // Fall back to the HTTP status when the server response is not XML.
    }
    return `Request failed (${response.status} ${response.statusText}).`;
  }

  function parseXML(text) {
    const document = new DOMParser().parseFromString(text, "application/xml");
    if (document.getElementsByTagName("parsererror").length > 0) {
      throw new Error("The server returned an invalid XML response.");
    }
    return document;
  }

  function elements(parent, name) {
    return Array.from(parent.getElementsByTagNameNS("*", name));
  }

  function textOf(parent, name) {
    return elements(parent, name)[0]?.textContent || "";
  }

  async function listBuckets(selectBucket = "") {
    const response = await signedRequest("GET", "/");
    const xmlDocument = parseXML(await response.text());
    const buckets = elements(xmlDocument, "Bucket")
      .map((bucket) => textOf(bucket, "Name"))
      .filter(Boolean);
    bucketList.replaceChildren();
    for (const bucket of buckets) {
      const item = document.createElement("li");
      item.className = "bucket-row";
      item.dataset.selected = String(bucket === state.bucket);

      const select = document.createElement("button");
      select.className = "bucket-select";
      select.type = "button";
      select.textContent = bucket;
      select.title = bucket;
      select.addEventListener("click", () => runWithStatus(select, () => selectBucketView(bucket)));
      item.append(select);
      bucketList.append(item);
    }
    document.querySelector("#empty-buckets").hidden = buckets.length > 0;
    if (selectBucket && buckets.includes(selectBucket)) {
      state.bucket = selectBucket;
    } else if (state.bucket && !buckets.includes(state.bucket)) {
      state.bucket = "";
    }
    updateBucketSelection();
    if (state.bucket) {
      await listObjects();
    } else {
      objectsPanel.hidden = true;
    }
    return buckets;
  }

  function updateBucketSelection() {
    for (const row of bucketList.children) {
      row.dataset.selected = String(row.querySelector("button").textContent === state.bucket);
    }
    objectsPanel.hidden = !state.bucket;
    document.querySelector("#selected-bucket").textContent = state.bucket;
  }

  async function selectBucketView(bucket) {
    state.bucket = bucket;
    updateBucketSelection();
    await listObjects();
  }

  async function listObjects() {
    if (!state.bucket) {
      return;
    }
    setStatus(appStatus, `Loading objects in ${state.bucket}...`);
    const objects = [];
    let token = "";
    const seenTokens = new Set();
    for (let page = 0; page < 10000; page += 1) {
      const query = [["list-type", "2"], ["max-keys", "1000"]];
      if (token) {
        query.push(["continuation-token", token]);
      }
      const response = await signedRequest("GET", bucketPath(state.bucket), query);
      const document = parseXML(await response.text());
      for (const content of elements(document, "Contents")) {
        objects.push({
          key: textOf(content, "Key"),
          size: Number(textOf(content, "Size")),
          modified: textOf(content, "LastModified"),
        });
      }
      const truncated = textOf(document, "IsTruncated") === "true";
      const nextToken = textOf(document, "NextContinuationToken");
      if (!truncated) {
        break;
      }
      if (!nextToken || seenTokens.has(nextToken)) {
        throw new Error("The server returned an invalid object-listing continuation token.");
      }
      seenTokens.add(nextToken);
      token = nextToken;
      if (page === 9999) {
        throw new Error("The listing is too large to display in one view.");
      }
    }
    renderObjects(objects);
    setStatus(appStatus, `Loaded ${objects.length} object${objects.length === 1 ? "" : "s"}.`, "success");
  }

  function formatSize(size) {
    if (size < 1024) {
      return `${size} B`;
    }
    const units = ["KB", "MB", "GB", "TB"];
    let value = size / 1024;
    let unit = 0;
    while (value >= 1024 && unit < units.length - 1) {
      value /= 1024;
      unit += 1;
    }
    return `${value.toFixed(value >= 10 ? 0 : 1)} ${units[unit]}`;
  }

  function renderObjects(objects) {
    objectList.replaceChildren();
    for (const object of objects) {
      const row = document.createElement("tr");
      const keyCell = document.createElement("td");
      keyCell.className = "object-key";
      keyCell.textContent = object.key;
      const sizeCell = document.createElement("td");
      sizeCell.textContent = formatSize(object.size);
      const modifiedCell = document.createElement("td");
      const modified = new Date(object.modified);
      modifiedCell.textContent = Number.isNaN(modified.getTime()) ? object.modified : modified.toLocaleString();
      const actionCell = document.createElement("td");
      const download = document.createElement("button");
      download.className = "quiet-button download-button";
      download.type = "button";
      download.textContent = "Download";
      download.addEventListener("click", () => downloadObject(object.key, download));
      actionCell.append(download);
      row.append(keyCell, sizeCell, modifiedCell, actionCell);
      objectList.append(row);
    }
    document.querySelector("#object-count").textContent = String(objects.length);
    document.querySelector("#empty-objects").hidden = objects.length > 0;
  }

  async function downloadObject(key, button) {
    button.disabled = true;
    setStatus(appStatus, `Downloading ${key}...`);
    try {
      const response = await signedRequest("GET", objectPath(state.bucket, key));
      const blob = await response.blob();
      const url = URL.createObjectURL(blob);
      const link = document.createElement("a");
      link.href = url;
      link.download = key.split("/").pop() || key;
      document.body.append(link);
      link.click();
      link.remove();
      setTimeout(() => URL.revokeObjectURL(url), 1000);
      setStatus(appStatus, `Downloaded ${key}.`, "success");
    } catch (error) {
      setStatus(appStatus, error.message, "error");
    } finally {
      button.disabled = false;
    }
  }

  async function runWithStatus(button, action) {
    button.disabled = true;
    setStatus(appStatus, "Working...");
    try {
      await action();
    } catch (error) {
      setStatus(appStatus, error.message, "error");
    } finally {
      button.disabled = false;
    }
  }

  loginForm.addEventListener("submit", async (event) => {
    event.preventDefault();
    const accessKey = document.querySelector("#access-key").value.trim();
    const secretInput = document.querySelector("#secret-key");
    const secretKey = secretInput.value;
    const region = document.querySelector("#region").value.trim();
    secretInput.value = "";
    if (!window.isSecureContext || !crypto.subtle) {
      setStatus(loginStatus, "Secure browser cryptography is unavailable. Use localhost or HTTPS.", "error");
      return;
    }
    state.accessKey = accessKey;
    state.secretKey = secretKey;
    state.region = region;
    try {
      await listBuckets();
      loginPanel.hidden = true;
      consolePanel.hidden = false;
      setStatus(appStatus, "Connected to Tinio.", "success");
    } catch (error) {
      state.accessKey = "";
      state.secretKey = "";
      state.region = "";
      setStatus(loginStatus, error.message, "error");
    }
  });

  document.querySelector("#create-bucket-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const form = event.currentTarget;
    if (!form.reportValidity()) {
      return;
    }
    const bucket = document.querySelector("#new-bucket-name").value.trim();
    await runWithStatus(form.querySelector("button"), async () => {
      await signedRequest("PUT", bucketPath(bucket));
      document.querySelector("#new-bucket-name").value = "";
      await listBuckets(bucket);
      setStatus(appStatus, `Created bucket ${bucket}.`, "success");
    });
  });

  document.querySelector("#refresh-buckets").addEventListener("click", (event) => {
    runWithStatus(event.currentTarget, () => listBuckets());
  });

  document.querySelector("#refresh-objects").addEventListener("click", (event) => {
    runWithStatus(event.currentTarget, () => listObjects());
  });

  document.querySelector("#delete-bucket").addEventListener("click", (event) => {
    if (!state.bucket || !confirm(`Delete bucket "${state.bucket}"? The bucket must be empty.`)) {
      return;
    }
    const bucket = state.bucket;
    runWithStatus(event.currentTarget, async () => {
      await signedRequest("DELETE", bucketPath(bucket));
      state.bucket = "";
      await listBuckets();
      setStatus(appStatus, `Deleted bucket ${bucket}.`, "success");
    });
  });

  const fileInput = document.querySelector("#file-input");
  const objectKeyInput = document.querySelector("#object-key");
  fileInput.addEventListener("change", () => {
    if (fileInput.files[0] && (!objectKeyInput.value || objectKeyInput.dataset.autofilled === "true")) {
      objectKeyInput.value = fileInput.files[0].name;
      objectKeyInput.dataset.autofilled = "true";
    }
  });
  objectKeyInput.addEventListener("input", () => {
    objectKeyInput.dataset.autofilled = "false";
  });

  document.querySelector("#upload-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const form = event.currentTarget;
    if (!form.reportValidity()) {
      return;
    }
    const file = fileInput.files[0];
    const key = objectKeyInput.value;
    if (!file || encoder.encode(key).length > 1024 || key.includes("\0")) {
      setStatus(appStatus, "Choose a file and enter an object key up to 1024 bytes.", "error");
      return;
    }
    await runWithStatus(form.querySelector("button"), async () => {
      await signedRequest(
        "PUT",
        objectPath(state.bucket, key),
        [],
        file,
        file.type || "application/octet-stream",
      );
      await listObjects();
      fileInput.value = "";
      objectKeyInput.value = "";
      objectKeyInput.dataset.autofilled = "false";
      setStatus(appStatus, `Uploaded ${key}.`, "success");
    });
  });

  document.querySelector("#logout-button").addEventListener("click", () => {
    state.accessKey = "";
    state.secretKey = "";
    state.region = "";
    state.bucket = "";
    bucketList.replaceChildren();
    objectList.replaceChildren();
    loginPanel.hidden = false;
    consolePanel.hidden = true;
    document.querySelector("#access-key").value = "";
    setStatus(loginStatus, "Signed out.");
  });
})();
