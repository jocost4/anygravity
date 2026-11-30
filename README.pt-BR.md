<p align="center">
  <a href="README.md"><b>🇺🇸 English</b></a> •
  <a href="README.pt-BR.md"><b>🇧🇷 Português (Brasil)</b></a>
</p>

# Anygravity

[![Status](https://img.shields.io/badge/Status-Descontinuado-red.svg?style=flat)]()
[![Versão Go](https://img.shields.io/badge/Go-1.22+-00ADD8?style=flat&logo=go&logoColor=white)](https://go.dev/)
[![Licença: MIT](https://img.shields.io/badge/Licen%C3%A7a-MIT-blue.svg?style=flat)](LICENSE)

> [!CAUTION]
> **Projeto Descontinuado — Risco de Banimento no Google**
>
> Este proxy foi **descontinuado** e não deve mais ser utilizado.
>
> O Google atualizou e endureceu a aplicação dos Termos de Serviço do **Google Antigravity**, proibindo explicitamente o uso de bridges/proxies de terceiros, encapsulamento do Antigravity (`agy`) em outros harnesses de agentes (como Hermes, OpenCode, OpenClaw, etc.), loops automatizados e reutilização de credenciais/tokens. Continuar usando este proxy coloca sua conta Google / Antigravity sob **alto risco de suspensão ou banimento**.
>
> **Alternativas seguras:**
> - Usar o Google Antigravity diretamente pelo app/IDE oficial com login interativo do Google.
> - Para agentes externos e harnesses customizados, utilizar uma **API key oficial do Google AI Studio** ou conta **Gemini Enterprise**.

Uma ponte leve e de alta performance escrita em Go puro (zero dependências externas, zero CGO) que expõe o CLI oficial Google Antigravity (`agy`) como uma API compatível com OpenAI e Anthropic. Permite que qualquer agente de código ou cliente LLM (Hermes, Claude Code, Cursor, OpenCode, Aider, etc.) utilize sua assinatura do Google Antigravity para inferência, chamadas de ferramentas (*tool calling*) e fluxos multiagente.

---

## Recursos

- **Suporte Dual-Protocol:** Compatível com **OpenAI Chat Completions** (`/v1/chat/completions`) e **Anthropic Messages API** (`/v1/messages`, `/messages`) com streaming Server-Sent Events (SSE) completo.
- **Parser de Tool Calling:** Extração automática de blocos `<tool_call>` e chamadas de função nativas convertidas para os esquemas de ferramentas esperados pelos clientes.
- **Descoberta Dinâmica de Modelos:** Consulta automaticamente o catálogo do `agy models` local e expõe os modelos disponíveis via `GET /v1/models`.
- **Mapeamento de Esforço de Raciocínio:** O parâmetro padrão `reasoning_effort` (`low`, `medium`, `high`, `xhigh`) é mapeado dinamicamente para os níveis de esforço correspondentes no Antigravity.
- **Monitoramento de Quota e Consumo:** Consulta em tempo real via `GET /v1/usage` dos limites de 5 horas e semanais de cada família de modelos.
- **Sincronização de Estado por Delta:** Mantém continuidade 1:1 com a conversa no Antigravity Brain transmitindo apenas os deltas de cada turno, evitando explosão de tokens.
- **Modelos Swarm Pipeline:** `swarm:pair` e `swarm:review` encadeiam dois modelos (planejar → construir, ou rascunhar → revisar), enviando o estágio 1 como reasoning e o estágio 2 como resposta. Veja [Modelos Swarm Pipeline](#modelos-swarm-pipeline).
- **Isolamento de Processos:** Executa instâncias do `agy` em grupos de processos dedicados (`setpgid`), garantindo encerramento limpo de processos filhos em caso de cancelamento ou timeout.
- **Baixíssimo Consumo:** Consome ~3 MB de RAM, binário estático único compilado em Go padrão.

---

## Arquitetura

```mermaid
flowchart LR
    A["Agente de IA / Cliente<br>(Hermes, Claude Code, Cursor)"] -->|OpenAI /v1/chat/completions<br>ou Anthropic /v1/messages| B["Anygravity Go Proxy (:20130)"]
    B -->|Fluxo STDIN / CLI agy| C["Backend Google Antigravity"]
    C -.->|transcript.jsonl / SSE| B
    B -->|Stream SSE + Tool Calls| A
```

---

## Início Rápido

### Compilar a partir do código-fonte

Requer Go 1.22+:

```bash
git clone https://github.com/jocost4/anygravity.git
cd anygravity
go build -o anygravity main.go
./anygravity
```

O proxy inicia em `http://127.0.0.1:20130`.

### Executar como serviço systemd (Modo Usuário)

```bash
./install.sh --user

# Gerenciar serviço
systemctl --user status anygravity
journalctl --user -u anygravity -f
systemctl --user restart anygravity
```

### Bind em Rede Local (LAN) e Tailscale

Por padrão, o Anygravity escuta apenas em `127.0.0.1:20130`. Você pode fazer bind em outros endereços da rede local ou do Tailscale via `HOST` / `BIND_ADDR` ou pelas flags `-host` / `-bind` (separados por vírgula ou repetidos):

```bash
# Bind em localhost + IP(s) do Tailscale (detecção automática)
./anygravity -host 127.0.0.1,tailscale

# Bind em localhost + IP(s) privados da LAN (detecção automática)
./anygravity -host 127.0.0.1,lan

# Bind em IPs específicos, nomes de interface ou hostname MagicDNS do Tailscale
./anygravity -host 127.0.0.1,192.168.1.50,mybox.tail1234.ts.net
./anygravity -host 127.0.0.1,tailscale0

# Ou via variáveis de ambiente (também suportado pelo ./install.sh)
HOST="127.0.0.1,tailscale" ANYGRAVITY_API_KEY="sua-chave-secreta" ./install.sh --user
```

> **Nota de segurança:** Sempre defina `ANYGRAVITY_API_KEY` ao fazer bind em endereços que não sejam loopback (`lan`, `tailscale`, `0.0.0.0` ou IPs de LAN/Tailscale).

---

## Configuração

### Hermes Agent

Adicione o Anygravity como provedor customizado em `~/.hermes/config.yaml`:

```yaml
custom_providers:
  - name: Anygravity (localhost:20130)
    base_url: http://localhost:20130/v1
    api_key: anygravity-local
```

*(Os modelos são descobertos automaticamente via `GET /v1/models`)*.

Para definir um modelo padrão no Hermes:
```bash
hermes config set model.default gemini-3.8-flash
```

### Claude Code & Clientes Anthropic

Aponte a URL base da Anthropic para o Anygravity:

```bash
export ANTHROPIC_BASE_URL="http://localhost:20130"
export ANTHROPIC_API_KEY="anygravity-local"
claude
```

### Clientes OpenAI / SDKs

```bash
export OPENAI_BASE_URL="http://localhost:20130/v1"
export OPENAI_API_KEY="anygravity-local"
```

---

## Modelos Suportados

O Anygravity mapeia requisições dinamicamente para os modelos disponíveis no seu `agy` local:

| ID do Modelo | Nome no Backend | Níveis de Esforço (*Thinking*) | Melhor Para |
| :--- | :--- | :--- | :--- |
| `gemini-4-argon` | Gemini 4 Argon | `low`, `medium`, `high` | Raciocínio de fronteira, arquiteturas complexas e debugging crítico |
| `gemini-4-hydrogen` | Gemini 4 Hydrogen | `low`, `medium`, `high`, `xhigh` | Loops de programação rápidos, subagentes e edições contínuas |
| `gemini-pro-orchestrator-g1-pro` | Orchestrator (Argon) | Roteamento nativo | Coordenação multiagente e decomposição de tarefas |
| `gemini-3.8-flash` | Gemini 3.8 Flash | `low`, `medium`, `high` | Tarefas do dia a dia, comandos de terminal e scripts rápidos |
| `claude-opus-5-5` | Claude Opus 5.5 | `low`, `medium`, `high` | Análise profunda e design de sistemas |
| `claude-sonnet-5-5` | Claude Sonnet 5.5 | `low`, `medium`, `high` | Programação ágil e contexto longo |
| `gpt-oss-120b` | GPT-OSS 120B | `medium` | Raciocínio com pesos abertos |

---

## Pool de Múltiplas Contas (Multi-Account)

Agrupe múltiplas contas Google (ex.: separação entre contas pessoais e empresariais) sob um único endpoint. Cada conta funciona como um perfil isolado do `agy` em `~/.anygravity/profiles/<nome>` (utilizado como `$HOME` do agy; configure outra raiz com `ANYGRAVITY_PROFILES_DIR`).

```bash
./anygravity auth conta1     # alias: login. Abre o agy; faça login no navegador uma vez e saia (/exit)
./anygravity auth conta2
./anygravity accounts        # lista os perfis cadastrados
```

> [!WARNING]
> **Aviso de Uso Justo e Termos de Serviço (Use por sua conta e risco):**  
> O suporte a múltiplas contas foi desenvolvido para cenários legítimos de trabalho, como balanceamento entre licenças pagas de uma equipe ou alternância entre conta pessoal e corporativa.
> 
> Encadear múltiplos períodos de testes gratuitos (como testes do Google One AI Premium ou Google AI Ultra) ou automatizar a rotação de contas para contornar limites de cota **viola os Termos Adicionais de Serviço de IA Generativa do Google e as Políticas de Testes Promocionais**. Failovers rápidos e automatizados originados da mesma máquina/IP podem acionar os sistemas automáticos de detecção de abuso, acarretando no cancelamento dos testes ou suspensão das contas/perfis de pagamento (Google Pay).
> 
> **O Anygravity disponibiliza esta funcionalidade estritamente para fins educacionais e de roteamento legítimo. Você é o único responsável pela conformidade com os termos de serviço dos seus provedores. Use por sua conta e risco.**
> 
> **Como desativar / manter o modo clássico (legacy):**
> - Por padrão, se não houver pastas criadas em `~/.anygravity/profiles/`, o Anygravity roda no modo clássico de conta única.
> - Para forçar a desativação do pool mesmo com pastas de perfis existentes, defina `ANYGRAVITY_DISABLE_POOL=1` ou execute o binário com `--disable-pool`.

- Os perfis são detectados na inicialização e a cada 60s (sem necessidade de reiniciar o serviço). Sem perfis (ou quando desativado), o Anygravity roda no modo de conta única exatamente como antes.
- As requisições são distribuídas em round-robin; sessões ativas permanecem na conta dona de sua conversa.
- Ao ocorrer erro de cota ou rate-limit (429), a conta é pausada temporariamente (`ANYGRAVITY_QUOTA_COOLDOWN`, padrão `30m`) e a requisição tenta a próxima conta saudável com **prompt completo (fresh anchor)**, já que os IDs de conversa são isolados por conta. Se todas as contas se esgotarem, requisições não-streaming retornam `429`.
- `GET /v1/accounts` relata a disponibilidade, cota restante e tempo de cooldown de cada conta; `GET /v1/usage` agrega os limites de todas as contas do pool.

---

## Modelos Swarm Pipeline

Modelos swarm são modelos virtuais que executam um **pipeline colaborativo de 2 estágios** sobre dois modelos reais do `agy`. Use-os como qualquer outro modelo; eles aparecem em `GET /v1/models`, então Hermes, Cursor, OpenCode e outros clientes os listam automaticamente.

| ID do modelo (aliases) | Estágio 1 → enviado como reasoning | Estágio 2 → enviado como conteúdo |
| :--- | :--- | :--- |
| `swarm:pair` (`swarm:code`, `swarm:duo`) | `gemini-3.8-flash-high` — **Arquiteto**: analisa o pedido e gera um plano acionável | `claude-sonnet-5-5-high` — **Construtor**: implementa a resposta final a partir do plano |
| `swarm:review` (`swarm:audit`) | `claude-sonnet-5-5-high` — **Implementador**: rascunha a solução | `gemini-4-argon-high` — **Revisor**: revisão profunda, casos de borda, verificação e resposta final corrigida |

```bash
curl http://127.0.0.1:20130/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"swarm:pair","stream":true,"messages":[{"role":"user","content":"Escreva um cache LRU thread-safe em Go"}]}'
```

- **Streaming:** os tokens do Estágio 1 chegam como deltas `reasoning_content` (OpenAI `/v1/chat/completions`) ou um bloco `thinking` com `thinking_delta` (Anthropic `/v1/messages`); os do Estágio 2 chegam como `content` / `text_delta` normais. O Estágio 1 é acumulado e entregue ao Estágio 2 junto com a conversa original.
- **Sem streaming:** `choices[0].message.content` traz a resposta do Estágio 2 e `choices[0].message.reasoning_content` o plano do Estágio 1 (Anthropic: um bloco `thinking` seguido de um bloco `text`).
- **Resiliência:** se o Estágio 1 falhar ou vier vazio, o Estágio 2 roda direto sobre o prompt original e a requisição continua funcionando (uma nota curta é adicionada ao stream de reasoning).
- **Pool de contas:** os dois estágios rodam sob o ambiente de conta do pool; falha de cota/autenticação em qualquer estágio faz failover para a próxima conta saudável (veja acima).
- **Tool calling:** requisições com `tools` (loops de agente) e requisições auxiliares (títulos, resumos) pulam o pipeline e rodam apenas no modelo do Estágio 2, para que clientes com tool calling continuem funcionando. Cada estágio usa uma conversa descartável do `agy`, então requisições swarm são stateless no Anygravity.
- Custo: uma requisição swarm consome uma requisição em cada um dos dois modelos.

## Referência da API HTTP

| Método | Endpoint | Descrição |
| :--- | :--- | :--- |
| `GET` | `/health` | Checagem de saúde, tempo ativo, número de goroutines e uso de memória |
| `GET` | `/metrics` | Métricas Prometheus (total de requisições, latência e memória) |
| `GET` | `/v1/models` | Lista modelos disponíveis (formato OpenAI) |
| `GET` | `/v1/models/{id}` | Metadados de um modelo específico |
| `GET` | `/v1/usage` | Quota de uso da assinatura Antigravity (baldes de 5h e semanal) |
| `POST` | `/v1/chat/completions` | OpenAI Chat Completions (streaming e não-streaming) |
| `POST` | `/v1/messages` | Anthropic Messages API (streaming e não-streaming) |
| `POST` | `/messages` | Alias da API Anthropic Messages |
| `GET` | `/api/tags` | Compatibilidade de tags do Ollama |
| `POST` | `/api/show` | Compatibilidade de informações de modelo do Ollama |

---

## Servidor MCP Integrado

O repositório inclui um servidor MCP standalone opcional que expõe habilidades e subagentes do Antigravity diretamente ao Hermes:

```yaml
# Adicionar em ~/.hermes/config.yaml sob mcp_servers:
mcp_servers:
  antigravity:
    command: python3
    args: ["/caminho/para/anygravity/mcp/antigravity_mcp_server.py"]
```

---

## Testes

Execute a suíte de testes:

```bash
go test -v ./...
```

---

## Licença

Licença MIT. Consulte o arquivo [LICENSE](LICENSE) para mais detalhes.
