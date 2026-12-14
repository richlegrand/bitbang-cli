"""Request bodies through Firefox.

A browser without `Request.body` (Firefox until recently: 146 lacks it, 162
has it; Samsung Internet before 20, Chrome before 105) can't stream a request
body from a service worker, so `sw.js` buffers it instead. That branch was
once missing: every POST went out with no body at all and no error, which
surfaced as a login failure in whatever app was being proxied. The rest of the
suite runs on Chromium and saw none of it.

On a current Firefox these take the streaming path like Chromium. The
buffered path's own coverage is bitbang-server's `web_test/label-sw.test.js`
(`readUnstreamableBody` and `sendBody`), which doesn't depend on finding a
browser without it. These stay because POST bodies through Firefox have to
arrive intact either way.

These run against the deployed `sw.js`, so they fail until a server carrying
a fix is deployed -- which is the point of having them.
"""

import json
import os

import pytest

from .frames import device_frame


def test_firefox_buffered_path_when_it_has_one(proxy_url, firefox_context):
    """Whether this Firefox takes the buffered path, so a run says which path
    the tests below covered: a pass means buffered, a skip means streaming.
    """
    page = firefox_context.new_page()
    page.goto(proxy_url, wait_until='networkidle')
    frame = device_frame(page)
    frame.locator('#heading').wait_for(timeout=30000)

    streams = frame.locator('body').evaluate(
        "() => !!(new Request('/x', {method: 'POST', body: 'ab'})).body")
    page.close()
    if streams:
        pytest.skip('this Firefox has Request.body, so the tests below take '
                    'the streaming path; the buffered path is covered in '
                    "bitbang-server's web_test")


def test_json_post_body_arrives(proxy_url, firefox_context):
    """A JSON POST is the shape that broke: the app got an empty body and
    answered 400, which reads as bad credentials rather than a lost body."""
    page = firefox_context.new_page()
    page.goto(proxy_url, wait_until='networkidle')
    frame = device_frame(page)
    frame.locator('#heading').wait_for(timeout=30000)

    result = frame.locator('body').evaluate('''() => {
        return fetch("/api/echo", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify({ test: "firefox" })
        }).then(r => r.json());
    }''')
    assert json.loads(result['echo']) == {'test': 'firefox'}
    page.close()


def test_binary_post_body_arrives_byte_exact(proxy_url, firefox_context):
    """Non-ASCII too, since buffering re-encodes and a length in characters
    rather than bytes would truncate exactly here."""
    page = firefox_context.new_page()
    page.goto(proxy_url, wait_until='networkidle')
    frame = device_frame(page)
    frame.locator('#heading').wait_for(timeout=30000)

    payload = {'pw': 'sécret-🔑-' + 'x' * 500}
    result = frame.locator('body').evaluate('''(el, payload) => {
        return fetch("/api/echo", {
            method: "POST",
            headers: { "Content-Type": "application/json" },
            body: JSON.stringify(payload)
        }).then(r => r.json());
    }''', payload)
    assert json.loads(result['echo']) == payload
    page.close()


def test_file_upload_is_not_silently_empty(listener, test_server, firefox_context,
                                           tmp_path_factory):
    """Upload failed the same way but worse: a 200 back and a zero-byte file,
    so it looked like it had worked."""
    home = str(tmp_path_factory.mktemp('ff-upload-home'))
    shared = os.path.join(home, 'shared')
    os.makedirs(shared)
    url = listener('serve', 'files', shared, '-files-upload',
                   '-server', test_server, '-ephemeral', home=home).url

    page = firefox_context.new_page()
    page.goto(url, wait_until='networkidle')
    frame = device_frame(page)
    frame.locator('body').wait_for(timeout=30000)

    content = 'upload-through-firefox-' + 'y' * 300
    status = frame.locator('body').evaluate('''async (el, text) => {
        const fd = new FormData();
        fd.append('file', new Blob([text], {type: 'text/plain'}), 'probe.txt');
        const r = await fetch('api/upload?path=/', {method: 'POST', body: fd});
        return r.status;
    }''', content)
    assert status == 200, f'upload returned {status}'

    landed = os.path.join(shared, 'probe.txt')
    assert os.path.exists(landed), 'upload reported success but wrote no file'
    with open(landed) as f:
        assert f.read() == content, 'uploaded file does not match what was sent'
    page.close()
