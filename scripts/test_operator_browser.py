"""Run via TestOperatorPasskeyChromium, which supplies isolated test servers."""

import base64
import json
import os
import sys
from urllib.parse import urlsplit
from urllib.request import Request, urlopen

from playwright.sync_api import expect, sync_playwright


public, fixture, first, other, expiring = sys.argv[1:]
parsed = urlsplit(public)
origin = f"{parsed.scheme}://{parsed.netloc}"
operator = public + "/operator"
draft = public + "/approve/" + first
another = public + "/approve/" + other
short_lived = public + "/approve/" + expiring
token = "review-admin-token-0123456789012345"
session_name = "__Host-strandock-operator"


def control(path, method="POST"):
    with urlopen(Request(fixture + path, method=method), timeout=5) as response:
        data = response.read()
        return json.loads(data) if data else None


def execution(draft_id):
    return control("/state/" + draft_id, "GET")["execution"]


def virtual_authenticator(context, page):
    cdp = context.new_cdp_session(page)
    cdp.send("WebAuthn.enable")
    info = cdp.send("WebAuthn.addVirtualAuthenticator", {"options": {
        "protocol": "ctap2", "transport": "internal", "hasResidentKey": True,
        "hasUserVerification": True, "isUserVerified": True,
        "automaticPresenceSimulation": True,
    }})
    return cdp, info["authenticatorId"]


def register(page, name):
    page.goto(operator)
    page.get_by_label("Device name").fill(name)
    page.get_by_label("Operator access token", exact=True).first.fill(token)
    page.get_by_role("button", name="Register passkey").click()
    expect(page.get_by_text("Signed in as operator.", exact=False)).to_be_visible()


def login(page, url):
    page.goto(url)
    page.get_by_role("button", name="Sign in with a passkey").click()
    expect(page.get_by_role("button", name="Approve and execute")).to_be_visible()
    expect(page).to_have_url(url)


def form(page):
    return {
        "action": "execute",
        "csrf": page.locator('input[name="csrf"]').input_value(),
        "revision": page.locator('input[name="revision"]').input_value(),
    }


def provider_form(page, **fields):
    return {name: page.locator(f'input[name="{name}"]').input_value()
            for name in ("csrf", "execution", "turn")} | fields


def api(context, method, url, *, headers=None, **options):
    # Playwright's API client uses OS DNS, unlike the isolated Chromium.
    # Connect to the same TLS proxy and send the browser's origin and cookies.
    headers = {"Host": parsed.netloc, **(headers or {})}
    headers.setdefault("Cookie", "; ".join(f"{c['name']}={c['value']}" for c in context.cookies(url)))
    loopback = url.replace(origin, f"https://127.0.0.1:{parsed.port}", 1)
    return context.request.fetch(loopback, method=method, headers=headers, max_redirects=0, **options)


def submit(context, url, fields, request_origin=origin):
    return api(context, "POST", url, form=fields, headers={"Origin": request_origin})


def session(context):
    return next(cookie for cookie in context.cookies() if cookie["name"] == session_name)


with sync_playwright() as playwright:
    browser = playwright.chromium.launch(
        executable_path=os.getenv("STRANDOCK_CHROMIUM_PATH"),
        args=["--host-resolver-rules=MAP review.strandock.test 127.0.0.1",
              "--no-proxy-server", "--ignore-certificate-errors"],
    )
    context = browser.new_context(ignore_https_errors=True, viewport={"width": 390, "height": 844})
    page = context.new_page()
    cdp, authenticator = virtual_authenticator(context, page)
    page.goto(draft)
    expect(page.get_by_text("Private draft original")).to_have_count(0)
    assert api(context, "HEAD", draft).status == 405
    assert api(context, "POST", draft, form={"action": "execute"}).status == 403
    assert submit(context, draft, {"action": "execute"}).status == 401
    assert not execution(first)
    for invalid_origin in ("null", "http://internal.invalid", "https://wrong.invalid"):
        assert api(context, "POST", operator + "/login/begin", data={},
                                    headers={"Origin": invalid_origin}).status == 403
    assert api(context, "GET", operator + "/register/begin").status == 405
    assert api(context, "POST", operator + "/register/begin", data={"label": "Unauthorized"},
                                headers={"Origin": origin}).status == 401
    assert api(context, "POST", operator + "/register/begin", form={"token": token},
                                headers={"Origin": origin}).status == 400

    register(page, "Primary test device")
    assert len(cdp.send("WebAuthn.getCredentials", {"authenticatorId": authenticator})["credentials"]) == 1
    assert not execution(first)
    cookie = session(context)
    assert cookie["secure"] and cookie["httpOnly"] and cookie["sameSite"] == "Lax"
    assert cookie["path"] == "/" and "strandock" not in cookie["value"].lower()
    logout = page.locator('input[name="csrf"]').input_value()
    assert submit(context, operator + "/logout", {"csrf": "wrong"}).status == 403
    page.get_by_role("button", name="Sign out", exact=True).click()
    expect(page.get_by_role("button", name="Sign in with a passkey")).to_be_visible()
    assert api(context, "POST", operator + "/logout", form={"csrf": logout}, headers={
        "Origin": origin, "Cookie": session_name + "=" + cookie["value"],
    }).status == 403

    # Start from the original deep link and capture the real signed assertion.
    begin = {}
    signed = {}
    def capture(route):
        signed["body"] = route.request.post_data
        signed["cookie"] = route.request.all_headers()["cookie"]
        route.continue_()

    page.route("**/operator/login/finish", capture)
    page.on("response", lambda response: begin.update(response.json())
            if response.url == operator + "/login/begin" and response.ok else None)
    login(page, draft)
    page.unroute("**/operator/login/finish", capture)
    assert begin["publicKey"]["rpId"] == parsed.hostname
    assert begin["publicKey"]["userVerification"] == "required"
    assert api(context, "POST", operator + "/login/finish", data=signed["body"], headers={
        "Origin": origin, "Cookie": signed["cookie"], "Content-Type": "application/json",
    }).status == 401
    assert cookie["value"] != session(context)["value"]
    assert not execution(first)
    approved_form = form(page)

    # A normal top-level navigation from a different site retains the session.
    messenger = "https://messenger.other.test/"
    page.route(messenger, lambda route: route.fulfill(body=f'<a href="{another}">Review another draft</a>',
                                                     content_type="text/html"))
    page.goto(messenger)
    page.get_by_role("link", name="Review another draft").click()
    expect(page.get_by_text("Private draft other")).to_be_visible()
    other_form = form(page)
    assert submit(context, another, approved_form).status == 403
    assert submit(context, draft, {**approved_form, "revision": other_form["revision"]}).status == 403
    assert submit(context, draft, {**approved_form, "csrf": ""}).status == 403
    assert submit(context, draft, approved_form, "https://wrong.invalid").status == 403
    control("/mutate")
    stale = submit(context, another, other_form)
    assert stale.status == 409 and "draft revision changed" in stale.text()
    assert not execution(other)
    page.goto(short_lived)
    expiring_form = form(page)
    control("/advance/31")
    expired = submit(context, short_lived, expiring_form)
    assert expired.status == 409 and "draft expired" in expired.text()
    assert not execution(expiring)
    assert api(context, "GET", public + "/v1/admin/deliveries").status == 401
    assert api(context, "GET", public + "/v1/admin/deliveries",
               headers={"Authorization": "Bearer " + token}).ok
    assert api(context, "POST", public + f"/v1/drafts/{first}/execute").status == 401
    assert not execution(first)
    page.goto(draft + "?action=execute")
    assert not execution(first)
    page.get_by_role("button", name="Approve and execute").click()
    expect(page.get_by_role("heading", name="Execution submitted")).to_be_visible()
    execution_id = execution(first)
    assert execution_id
    duplicate = submit(context, draft, approved_form)
    assert duplicate.ok and execution_id in duplicate.text() and execution(first) == execution_id
    page.goto(draft)
    expect(page.get_by_role("heading", name="Execution already submitted")).to_be_visible()
    expect(page.get_by_role("button", name="Approve and execute")).to_have_count(0)

    provider = control("/provider/initial")
    # Expiry ends only browser authorization. The provider question and approval
    # still wait for an operator, and both share the fresh browser session.
    control("/advance/1801")
    page.goto(public + provider["input"])
    expect(page.get_by_label("Answer", exact=True)).to_have_count(0)
    page.get_by_role("button", name="Sign in with a passkey").click()
    page.get_by_label("Answer", exact=True).fill("isolated test")
    provider_session = session(context)["value"]
    old_input = provider_form(page, action="questions", text_0="isolated test")
    page.get_by_role("button", name="Submit answers").click()
    expect(page.get_by_role("heading", name="Response submitted")).to_be_visible()
    page.goto(public + provider["approval"])
    old_approval = provider_form(page, action="accept")
    page.get_by_role("button", name="Approve once").click()
    expect(page.get_by_role("heading", name="Response submitted")).to_be_visible()
    assert control(f"/dispatch/{execution_id}", "GET") == {"start": 1, "answer": 1, "approve": 1}

    assert control("/provider/resumed") == provider
    for route, old_form in (("input", old_input), ("approval", old_approval)):
        url = public + provider[route]
        page.goto(url)
        fresh = provider_form(page, **{key: value for key, value in old_form.items()
                                      if key not in ("csrf", "execution", "turn")})
        assert old_form["csrf"] == fresh["csrf"]
        assert old_form["execution"] != fresh["execution"] and old_form["turn"] != fresh["turn"]
        assert session(context)["value"] == provider_session
        stale = submit(context, url, old_form)
        assert stale.status == 409 and "execution or turn changed" in stale.text(), stale.text()
        for _ in range(2):
            response = submit(context, url, fresh)
            assert response.ok, response.text()
    assert control(f"/dispatch/{fresh['execution']}", "GET") == {"resume": 1, "answer": 1, "approve": 1}
    # Refresh activity after the fixture's verification poll advances the clock.
    assert page.goto(draft).ok
    for _ in range(24):
        control("/advance/1798")
        assert page.goto(draft).ok
        expect(page.get_by_role("heading", name="Execution already submitted")).to_be_visible()
    control("/advance/25")
    page.goto(draft)
    expect(page.get_by_role("button", name="Sign in with a passkey")).to_be_visible()

    # Keep the HTTP Origin canonical while sending an assertion whose
    # clientData origin differs. WebAuthn must also check the signed origin.
    def wrong_assertion_origin(route):
        assertion = route.request.post_data_json
        encoded = assertion["response"]["clientDataJSON"]
        client = json.loads(base64.urlsafe_b64decode(encoded + "=" * (-len(encoded) % 4)))
        client["origin"] = "https://internal.invalid"
        assertion["response"]["clientDataJSON"] = base64.urlsafe_b64encode(
            json.dumps(client).encode()).decode().rstrip("=")
        route.continue_(post_data=json.dumps(assertion))

    page.route("**/operator/login/finish", wrong_assertion_origin)
    page.get_by_role("button", name="Sign in with a passkey").click()
    expect(page.get_by_role("status")).to_contain_text("Passkey sign-in failed", ignore_case=True)
    page.unroute("**/operator/login/finish", wrong_assertion_origin)

    # Expire a real assertion in flight, then verify recovery and another device.
    def expire(route):
        control("/advance/181")
        route.continue_()

    page.route("**/operator/login/finish", expire)
    page.get_by_role("button", name="Sign in with a passkey").click()
    expect(page.get_by_role("status")).to_contain_text("expired or already used")
    page.unroute("**/operator/login/finish", expire)
    login(page, another)
    second = browser.new_context(ignore_https_errors=True)
    device = second.new_page()
    virtual_authenticator(second, device)
    register(device, "Recovery test device")
    device.get_by_text("Recover access or remove a passkey").click()
    device.get_by_label("Registered passkey").select_option(label=device.locator("option").first.inner_text())
    device.get_by_label("Operator access token", exact=True).last.fill(token)
    device.once("dialog", lambda dialog: dialog.accept())
    device.get_by_role("button", name="Remove selected passkey").click()
    expect(device.get_by_role("button", name="Sign in with a passkey")).to_be_visible()
    page.goto(another)
    expect(page.get_by_role("button", name="Sign in with a passkey")).to_be_visible()
    options = api(context, "POST", operator + "/login/begin", data={}, headers={"Origin": origin}).json()
    primary = cdp.send("WebAuthn.getCredentials", {"authenticatorId": authenticator})["credentials"][0]["credentialId"]
    assert len(options["publicKey"]["allowCredentials"]) == 1
    assert options["publicKey"]["allowCredentials"][0]["id"] != base64.urlsafe_b64encode(
        base64.b64decode(primary)).decode().rstrip("=")
    login(device, another)
    page.get_by_text("Review with the operator access token").click()
    page.get_by_label("Operator access token", exact=True).fill(token)
    page.get_by_role("button", name="Review request").click()
    expect(page.get_by_text("Changed after preview")).to_be_visible()
    page.goto(draft)
    expect(page.get_by_role("button", name="Sign in with a passkey")).to_be_visible()
    assert not execution(other) and execution(first) == execution_id

    page.goto(operator)
    page.get_by_text("Recover access or remove a passkey").click()
    page.get_by_label("Operator access token", exact=True).last.fill(token)
    page.once("dialog", lambda dialog: dialog.accept())
    page.get_by_role("button", name="Remove all passkeys").click()
    expect(page.get_by_text("Recover access or remove a passkey")).to_be_visible()
    expect(page.locator("details")).not_to_have_attribute("open", "")
    device.goto(another)
    expect(device.get_by_role("button", name="Sign in with a passkey")).to_be_visible()
    device.get_by_role("button", name="Sign in with a passkey").click()
    expect(device.get_by_role("status")).to_contain_text("register an operator passkey first")
    register(device, "Replacement test device")
    browser.close()
    print("TLS proxy, mobile-width Chromium registration and deep-link sign-in, review isolation, single execution, provider responses, expiry and recovery passed")
