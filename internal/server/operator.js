"use strict";

const panel = document.querySelector("[data-operator]");
const status = document.querySelector("#passkey-status");

async function post(path, data) {
    const response = await fetch(panel.dataset.operator + path, {
        method: "POST",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(data),
        redirect: "error",
    });
    const result = await response.json();
    if (!response.ok) {
        throw new Error(result.message || "Request failed. Try again.");
    }
    return result;
}

async function ceremony(action, input) {
    const key = window.PublicKeyCredential;
    if (!window.isSecureContext || !key?.parseCreationOptionsFromJSON ||
        !key.parseRequestOptionsFromJSON || !key.prototype.toJSON) {
        throw new Error("Use the configured HTTPS address in an up-to-date browser, or review with the operator access token.");
    }
    const { publicKey } = await post("/" + action + "/begin", input);
    let credential;
    try {
        credential = action === "register"
            ? await navigator.credentials.create({ publicKey: key.parseCreationOptionsFromJSON(publicKey) })
            : await navigator.credentials.get({ publicKey: key.parseRequestOptionsFromJSON(publicKey) });
    } catch {
        throw new Error("The device did not complete verification. Try again with an available passkey, or use the operator access token.");
    }
    if (!credential) {
        throw new Error("No passkey was returned. Try again.");
    }
    await post("/" + action + "/finish", credential.toJSON());
}

let busy = false;
for (const form of panel.querySelectorAll("form[data-action]")) {
    form.addEventListener("submit", async event => {
        event.preventDefault();
        if (busy) {
            return;
        }
        busy = true;
        const button = event.submitter;
        if (button) {
            button.disabled = true;
        }
        status.textContent = "Waiting for verification…";
        const token = form.querySelector('input[type="password"]');
        try {
            const action = form.dataset.action;
            if (action === "recovery") {
                if (!button || !window.confirm(button.textContent.trim() + "? All operator browsers will be signed out.")) {
                    status.textContent = "";
                    return;
                }
                await post("/recovery", { token: token.value, action: button.value, id: form.querySelector("select")?.value });
            } else {
                const input = token ? { token: token.value, label: form.querySelector('input[type="text"]').value } : {};
                if (token) {
                    token.value = "";
                }
                await ceremony(action, input);
            }
            // Use the current page so a sign-in from a deep link returns to
            // the exact review. Sign-in itself never submits a review action.
            window.location.replace(window.location.href);
        } catch (error) {
            status.textContent = error.message || "Request failed. Try again.";
        } finally {
            if (token) {
                token.value = "";
            }
            if (button) {
                button.disabled = false;
            }
            busy = false;
        }
    });
}
