// SPDX-License-Identifier: Apache-2.0
// SPDX-FileCopyrightText: SUSE LLC
// SPDX-FileCopyrightText: The Rancher Desktop Authors

const element = (id) => document.getElementById(id);
const box = element("box");
const choose = element("choose");
const input = element("file");
const progress = element("progress");
const percentage = element("percentage");
const cancel = element("cancel");
const maxBytes = Number(box.dataset.maxBytes);

let request = null; // the upload in progress

function showError(message) {
  element("error").textContent = message;
}

function upload(file) {
  if (file.size > maxBytes) {
    showError(`${file.name} is too large. The limit is ${maxBytes / 2 ** 20} MiB.`);
    return;
  }
  showError("");
  element("filename").textContent = file.name;
  showProgress(0);
  box.hidden = true;
  element("upload").hidden = false;
  cancel.focus();

  // fetch doesn't report the progress of an upload.
  request = new XMLHttpRequest();
  request.upload.onprogress = (event) => {
    if (event.lengthComputable) {
      showProgress(event.loaded / event.total);
    }
  };
  request.upload.onload = () => {
    progress.value = 1;
    percentage.textContent = "Finishing…";
  };
  request.onload = () => {
    if (request.status === 201) {
      showResult(file.name, request.responseText.trim());
    } else {
      showError(failureMessage(request));
    }
  };
  request.onerror = () => showError("The connection to the server failed. The server may be busy, or there may be a problem with your network. Wait a minute and try again.");
  // This also runs after an error or a cancel.
  request.onloadend = () => {
    request = null;
    const hadFocus = document.activeElement === cancel;
    element("upload").hidden = true;
    box.hidden = false;
    if (hadFocus) {
      choose.focus();
    }
  };
  request.open("PUT", "/" + encodeURIComponent(file.name));
  request.send(file);
}

function showProgress(fraction) {
  progress.value = fraction;
  percentage.textContent = `${Math.floor(fraction * 100)}%`;
}

function failureMessage(response) {
  switch (response.status) {
    case 429: {
      const minutes = Math.ceil(Number(response.getResponseHeader("Retry-After")) / 60);
      const wait = minutes > 0 ? `in ${minutes} ${minutes === 1 ? "minute" : "minutes"}` : "later";
      return `Too many uploads from your network. Try again ${wait}.`;
    }
    case 503:
      return "The server is busy. Try again in a minute.";
    case 507:
      return "The server's storage is full. Please mention this in your GitHub issue.";
  }
  // Show only plain text, because a proxy may answer with an HTML page.
  const type = response.getResponseHeader("Content-Type") ?? "";
  const text = response.responseText.trim();
  if (type.toLowerCase().startsWith("text/plain") && text !== "") {
    return `The upload failed: ${text}`;
  }
  return `The upload failed with status ${response.status}.`;
}

function showResult(filename, url) {
  const result = element("result").content.cloneNode(true);
  const link = result.querySelector(".link");
  const copy = result.querySelector("button");
  result.querySelector(".filename").textContent = filename;
  link.textContent = url;
  copy.onclick = async () => {
    try {
      await navigator.clipboard.writeText(url);
    } catch {
      // Browsers offer navigator.clipboard only on https and localhost, and may
      // deny access to it. Select the link instead, so that the user can copy it
      // with the keyboard.
      getSelection().selectAllChildren(link);
      return;
    }
    copy.textContent = "Copied";
    setTimeout(() => { copy.textContent = "Copy"; }, 2000);
  };
  element("results").append(result);
}

choose.onclick = () => input.click();
cancel.onclick = () => request.abort();

input.onchange = () => {
  const file = input.files[0];
  // Otherwise choosing the same file again wouldn't cause a change event.
  input.value = "";
  // The user may have dropped a file while the file dialog was open.
  if (file && !request) {
    upload(file);
  }
};

// Without these, the browser would open a dropped file.
document.ondragover = (event) => event.preventDefault();
document.ondrop = (event) => {
  event.preventDefault();
  const items = [...event.dataTransfer.items].filter((item) => item.kind === "file");
  if (request || items.length === 0) {
    return;
  }
  if (items.length > 1) {
    showError("Choose one file. To send several, zip them first.");
    return;
  }
  if (items[0].webkitGetAsEntry()?.isDirectory) {
    showError("That is a folder. Zip it first, then upload the zip file.");
    return;
  }
  const file = items[0].getAsFile();
  if (file) {
    upload(file);
  }
};

box.hidden = false;
