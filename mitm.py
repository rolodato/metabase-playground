"""mbp's mitmproxy addon (mitm.go starts it): one proxy port for each instance, and the instance's name as the comment of
each of its requests, which the page can filter on. It follows instances.json, so an instance can be added while it runs."""

import asyncio
import json
import pathlib

from mitmproxy import ctx

CONF = pathlib.Path(__file__).with_name("instances.json")


class Instances:
    text = None
    ports = {}  # port -> instance name

    def running(self):
        self.task = asyncio.create_task(self.watch())  # kept: asyncio holds only a weak reference to a task

    async def watch(self):
        while True:
            text = CONF.read_text()
            if text != self.text:
                self.text = text
                conf = json.loads(text)
                self.ports = conf["ports"]
                ctx.options.update(mode=[f"regular@127.0.0.1:{p}" for p in self.ports])
            await asyncio.sleep(0.3)

    def requestheaders(self, flow):
        flow.comment = self.ports.get(str(flow.client_conn.sockname[1]), "")


addons = [Instances()]
