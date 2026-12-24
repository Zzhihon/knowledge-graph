"""Which model 智能问答 talks to: agent.ask when configured, else the shared api_keys pool."""

from __future__ import annotations

from unittest.mock import patch

import pytest

from agents import api_client
from agents.config import AskLLMConfig, _parse_ask_llm


def test_ask_section_is_optional() -> None:
    assert _parse_ask_llm(None) is None
    assert _parse_ask_llm({}) is None


def test_ask_section_needs_url_and_model() -> None:
    with pytest.raises(ValueError, match="base_url 和 model"):
        _parse_ask_llm({"model": "workbuddy/hy4std"})


def _config_with(ask: AskLLMConfig | None):
    class Agent:
        pass

    class Config:
        agent = Agent()

    Config.agent.ask = ask
    return Config()


def test_ask_client_uses_the_local_gateway_without_proxy(monkeypatch) -> None:
    monkeypatch.setenv("HTTPS_PROXY", "http://127.0.0.1:9")
    ask = AskLLMConfig(base_url="http://127.0.0.1:3425", model="workbuddy/hy4std")
    with patch("agents.config.load_config", return_value=_config_with(ask)):
        client, model = api_client.get_ask_client()

    assert model == "workbuddy/hy4std"
    assert str(client.base_url).rstrip("/") == "http://127.0.0.1:3425"
    assert client._client._trust_env is False


def test_ask_client_falls_back_to_the_pool_without_ask_section() -> None:
    with (
        patch("agents.config.load_config", return_value=_config_with(None)),
        patch.object(api_client, "get_anthropic_client", return_value=("pool", "m1")),
        patch.object(api_client, "get_fallback_client", return_value=("key0", "m0")),
    ):
        assert api_client.get_ask_client() == ("pool", "m1")
        assert api_client.get_ask_client(0) == ("key0", "m0")


def test_new_anthropic_ignores_env_without_mutating_os_environ(monkeypatch) -> None:
    import os

    monkeypatch.setenv("ANTHROPIC_API_KEY", "env-key-must-not-leak")
    monkeypatch.setenv("ANTHROPIC_AUTH_TOKEN", "env-token-must-not-leak")
    monkeypatch.setenv("ANTHROPIC_BASE_URL", "http://env-base.invalid")

    original_pop = os.environ.pop

    def forbid_pop(*args, **kwargs):
        raise AssertionError("os.environ.pop must not be called")

    monkeypatch.setattr(os.environ, "pop", forbid_pop)
    try:
        client = api_client._new_anthropic("explicit-key", "http://127.0.0.1:3425")
    finally:
        monkeypatch.setattr(os.environ, "pop", original_pop)

    assert client.api_key == "explicit-key"
    assert client.auth_token is None
    assert client.auth_headers == {"X-Api-Key": "explicit-key"}
    assert str(client.base_url).rstrip("/") == "http://127.0.0.1:3425"
    assert os.environ["ANTHROPIC_API_KEY"] == "env-key-must-not-leak"
    assert os.environ["ANTHROPIC_AUTH_TOKEN"] == "env-token-must-not-leak"
