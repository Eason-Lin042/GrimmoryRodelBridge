"""Real OPDS navigation/metadata parity check, after live_smoke/live_permissions.

Uses only the generated loopback test account and its isolated synthetic book.
It adds display metadata, a cover and test shelves. A temporary native OPDS
credential and the original OPDS server setting are cleaned up in finally.
No original EPUB bytes, personal libraries or progress are changed.
"""
import base64
import hashlib
import json
from pathlib import Path
import secrets
import struct
import time
import urllib.parse
import urllib.request
import xml.etree.ElementTree as ET
import zlib

from live_smoke import ADAPTER, DATA, ROOT, UPSTREAM, request

ATOM = "{http://www.w3.org/2005/Atom}"
DC = "{http://purl.org/dc/terms/}"
SEARCH = "{http://a9.com/-/spec/opensearch/1.1/}"


def local_path(address, base=ADAPTER):
    url = urllib.parse.urlsplit(address)
    assert url.scheme + "://" + url.netloc == base, "Unexpected resource host"
    return url.path + ("?" + url.query if url.query else "")


def cover_png():
    width, height = 300, 450

    def chunk(kind, body):
        return struct.pack(">I", len(body)) + kind + body + struct.pack(">I", zlib.crc32(kind + body))

    rows = b"".join(b"\0" + bytes((92, 56, 170) if y < height // 2 else (42, 110, 180)) * width for y in range(height))
    return (b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0))
            + chunk(b"IDAT", zlib.compress(rows)) + chunk(b"IEND", b""))


def upload_cover(book_id, jwt):
    boundary = "adapter-cover-" + secrets.token_hex(12)
    body = (f'--{boundary}\r\nContent-Disposition: form-data; name="file"; filename="opds-test.png"\r\n'
            "Content-Type: image/png\r\n\r\n").encode() + cover_png() + f"\r\n--{boundary}--\r\n".encode()
    req = urllib.request.Request(UPSTREAM + f"/api/v1/books/{book_id}/metadata/cover/upload", body,
                                 {"Authorization": "Bearer " + jwt, "Content-Type": "multipart/form-data; boundary=" + boundary})
    with urllib.request.urlopen(req, timeout=90) as result:
        assert result.status == 200


def main():
    account = json.loads((DATA / "api-test-account.json").read_text(encoding="utf-8"))
    client = json.loads((DATA / "client-test.json").read_text(encoding="utf-8"))
    assert account["username"] == "adapter_api_test" and client["username"].startswith("adapter_reader_")
    admin = request(UPSTREAM, "/api/v1/auth/login", account)[1]["accessToken"]
    user_jwt = request(UPSTREAM, "/api/v1/auth/login", {k: client[k] for k in ("username", "password")})[1]["accessToken"]
    token = client["adapterToken"]
    book_id = client["bookId"]
    book = request(UPSTREAM, f"/api/v1/books/{book_id}", token=admin)[1]
    library_id = book["libraryId"]
    library = request(UPSTREAM, f"/api/v1/libraries/{library_id}", token=admin)[1]
    assert library["name"].startswith("Adapter isolated test ")
    sources = []
    for source in library["paths"]:
        directory = Path(source["path"]).resolve()
        assert directory.is_relative_to((ROOT / ".local/grimmory/library").resolve())
        sources += list(directory.rglob("*.epub"))
    before = {str(path): hashlib.sha256(path.read_bytes()).hexdigest() for path in sources}
    user = request(UPSTREAM, "/api/v1/users/me", token=user_jwt)[1]
    assert not user["permissions"]["canAccessOpds"] and not user["permissions"]["admin"]
    title = "OPDS 展示测试 & " + str(book_id)
    metadata = dict(title=title, authors=["测试作者 & A", "作者二"], description="OPDS 简介 <escaped> & 中文",
                    publisher="测试出版社 & P", language="zh-Hans", categories=["展示测试"],
                    isbn10="0123456789", seriesName="OPDS 测试系列", seriesNumber=2.5)
    request(UPSTREAM, f"/api/v1/books/{book_id}/metadata", dict(metadata=metadata), token=admin, method="PUT")
    upload_cover(book_id, admin)

    def ensure_collection(endpoint, name, payload):
        existing = next((item for item in request(UPSTREAM, endpoint, token=user_jwt)[1] if item["name"] == name), None)
        return existing or request(UPSTREAM, endpoint, dict(name=name, **payload), token=user_jwt)[1]

    shelf = ensure_collection("/api/v1/shelves", f"OPDS test shelf {book_id}", dict(icon="pi pi-book", publicShelf=False))
    request(UPSTREAM, "/api/v1/books/shelves", dict(bookIds=[book_id], shelvesToAssign=[shelf["id"]], shelvesToUnassign=[]), token=user_jwt)
    magic = ensure_collection("/api/magic-shelves", f"OPDS test magic {book_id}",
                              dict(filterJson=json.dumps(dict(type="group", join="and", rules=[])), isPublic=False))
    # Keep a repeatable fixture if a previous test was interrupted after creation.
    magic = request(UPSTREAM, "/api/magic-shelves", dict(magic, filterJson=json.dumps(dict(type="group", join="and", rules=[]))), token=user_jwt)[1]

    def feed(path, adapter_token=token):
        return ET.fromstring(request(ADAPTER, path, token=adapter_token)[1])

    root = feed("/opds")
    assert len(root.findall(ATOM + "entry")) == 8
    for entry in root.findall(ATOM + "entry"):
        feed(local_path(entry.find(ATOM + "link").attrib["href"]))
    for path, expected in (("libraries", library["name"]), ("shelves", shelf["name"]),
                           ("magic-shelves", magic["name"]), ("authors", metadata["authors"][0]), ("series", metadata["seriesName"])):
        names = [entry.findtext(ATOM + "title") for entry in feed("/opds/" + path).findall(ATOM + "entry")]
        assert expected in names, (path, names)
    for scope, value in (("libraryId", library_id), ("shelfId", shelf["id"]), ("magicShelfId", magic["id"]),
                         ("author", metadata["authors"][0]), ("series", metadata["seriesName"]), ("q", title)):
        entries = feed("/opds/catalog?" + urllib.parse.urlencode({scope: value})).findall(ATOM + "entry")
        assert any(entry.findtext(ATOM + "id").endswith(f":book:{book_id}") for entry in entries), scope
    entry = feed("/opds/catalog?" + urllib.parse.urlencode({"q": title})).find(ATOM + "entry")
    assert [a.findtext(ATOM + "name") for a in entry.findall(ATOM + "author")] == metadata["authors"]
    for key, value in (("publisher", metadata["publisher"]), ("language", metadata["language"]), ("identifier", "urn:isbn:0123456789")):
        assert entry.findtext(DC + key) == value
    for link in entry.findall(ATOM + "link"):
        if link.attrib["rel"].startswith("http://opds-spec.org/image"):
            status, image, headers = request(ADAPTER, local_path(link.attrib["href"]), token=token)
            assert status == 200 and image and headers["Content-Type"].startswith("image/")
    descriptor = feed("/opds/search.opds")
    assert descriptor.find(SEARCH + "Url").attrib["template"] == ADAPTER + "/opds/catalog?q={searchTerms}"
    admin_token = request(ADAPTER, "/reader3/login", account)[1]["data"]["accessToken"]
    page = feed("/opds/catalog?size=1", admin_token)
    next_link = next(link for link in page.findall(ATOM + "link") if link.attrib["rel"] == "next")
    following = feed(local_path(next_link.attrib["href"]), admin_token)
    assert page.findtext(ATOM + "entry/" + ATOM + "id") != following.findtext(ATOM + "entry/" + ATOM + "id")

    # A native account exists only for this parity check, never for product use.
    settings = request(UPSTREAM, "/api/v1/settings", token=admin)[1]
    was_enabled = settings["opdsServerEnabled"]
    native = None
    try:
        if not was_enabled:
            request(UPSTREAM, "/api/v1/settings", [dict(name="OPDS_SERVER_ENABLED", value=True)], token=admin, method="PUT")
        password = secrets.token_urlsafe(32)
        native = request(UPSTREAM, "/api/v2/opds-users", dict(username="adapter-parity-" + secrets.token_hex(8), password=password), token=admin)[1]
        auth = {"Authorization": "Basic " + base64.b64encode((native["username"] + ":" + password).encode()).decode()}
        native_root = ET.fromstring(request(UPSTREAM, "/api/v1/opds", headers=auth)[1])
        assert [e.findtext(ATOM + "title") for e in root.findall(ATOM + "entry")] == [e.findtext(ATOM + "title") for e in native_root.findall(ATOM + "entry")]
        native_feed = ET.fromstring(request(UPSTREAM, f"/api/v1/opds/catalog?libraryId={library_id}", headers=auth)[1])
        native_entry = next(e for e in native_feed.findall(ATOM + "entry") if e.findtext(ATOM + "id").endswith(f":{book_id}"))
        for key in (ATOM + "title", ATOM + "summary", DC + "publisher", DC + "language", DC + "identifier"):
            assert entry.findtext(key) == native_entry.findtext(key), key
        assert [a.findtext(ATOM + "name") for a in native_entry.findall(ATOM + "author")] == metadata["authors"]
    finally:
        if native:
            request(UPSTREAM, f'/api/v2/opds-users/{native["id"]}', token=admin, method="DELETE")
        if not was_enabled:
            request(UPSTREAM, "/api/v1/settings", [dict(name="OPDS_SERVER_ENABLED", value=False)], token=admin, method="PUT")
    assert all(hashlib.sha256(Path(path).read_bytes()).hexdigest() == value for path, value in before.items())
    result = dict(bookId=book_id, libraryId=library_id, shelfId=shelf["id"], magicShelfId=magic["id"],
                  checkedAt=time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
                  result="real OPDS navigation, metadata/artwork, filtered scopes, paging, no-OPDS-permission access and native parity passed")
    (DATA / "opds-test-result.json").write_text(json.dumps(result, indent=2), encoding="utf-8")
    print(result["result"], flush=True)


if __name__ == "__main__":
    main()
