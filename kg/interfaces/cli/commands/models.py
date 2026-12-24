"""`kg models serve`: run the retrieval model server (see kg.retrieval.model_server)."""

from __future__ import annotations

import click


@click.group(name="models")
def models_group() -> None:
    """检索模型服务（向量和重排模型集中放在一台机器上）。"""


@models_group.command(name="serve")
@click.option("--host", default="127.0.0.1", show_default=True,
              help="监听地址；给其他机器用时填本机的 tailnet IP，不要填 0.0.0.0")
@click.option("--port", default=8790, show_default=True, type=int)
@click.option("--preload/--no-preload", default=True, show_default=True,
              help="启动时先加载默认的向量和重排模型")
def serve(host: str, port: int, preload: bool) -> None:
    """Hold the embedding and rerank models for every kg process."""
    from kg.retrieval.model_server import run

    run(host=host, port=port, preload=preload)
