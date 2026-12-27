"""Exercise the installed stdio server and CPU renderer without a display."""
import asyncio
import os
from pathlib import Path
from tempfile import TemporaryDirectory

from mcp import ClientSession, StdioServerParameters
from mcp.client.stdio import stdio_client


async def check():
    server = StdioServerParameters(command="blender-mcp", env={"PATH": os.environ["PATH"]})
    with TemporaryDirectory(dir="/tmp") as scratch:
        image = Path(scratch) / "preview.png"
        async with stdio_client(server) as streams, ClientSession(*streams) as client:
            await client.initialize()
            tools = await client.list_tools()
            if "blender_render_still" not in {tool.name for tool in tools.tools}:
                raise RuntimeError("Missing Blender render tool")
            result = await client.call_tool("blender_render_still", {
                "transport": "headless",
                "engine": "CYCLES", "device": "cpu", "samples": 1, "denoise": False,
                "resolution_x": 32, "resolution_y": 32, "output_path": str(image),
            })
            if result.isError:
                raise RuntimeError(str(result.content)[:1000])
            if not image.read_bytes().startswith(b"\x89PNG\r\n\x1a\n"):
                raise RuntimeError("Blender CPU render did not produce PNG")


if __name__ == "__main__":
    asyncio.run(asyncio.wait_for(check(), timeout=90))
