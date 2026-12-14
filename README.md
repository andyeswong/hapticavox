<p align="center">
  <img src="assets/banner.png" alt="HAPTICAvox: dos actuadores bajo el vidrio, ninguna bocina" width="100%">
</p>

<p align="center">
  <code>[ VOL.01 ]</code> &nbsp;·&nbsp; <code>STEAM DECK LCD / 28DE:1205</code> &nbsp;·&nbsp; <code>GO · HIDRAW · MCP</code>
</p>

---

### `/// ` QUE ES

El Steam Deck no tiene bocinas debajo de los trackpads: tiene **dos actuadores hapticos**, uno por lado, que normalmente
solo simulan un clic. **HAPTICAvox** los usa como bocinas. Toca **canciones MIDI** a dos voces, **habla** con voz
sintetizada, late como un **corazon**, y cualquier agente de la casa le puede **decir algo a Andres** por ahi.
Ademas, lo que suena se muestra en la pantalla del Deck, y abajo aparece una **burbuja por cada agente de
Freecanvas** que esta trabajando o te necesita, con su avatar: anillo blanco y puntos que se mueven mientras trabaja,
ambar si espera una aprobacion, rojo con "!" si pidio tu atencion. Lee todos los espacios de trabajo del tablero.

Todo esta escrito desde cero en **Go**, sin cgo ni dependencias: habla con el control por `hidraw` y se compila en un
binario estatico.

<p align="center">
  <img src="assets/pantalla-deck.png" alt="La pantalla del Deck mostrando un mensaje de SHALLAN sobre el fondo vivo" width="88%">
  <br><sub><code>LA PANTALLA DEL DECK · UN MENSAJE QUE LLEGO POR MCP, ENCIMA DEL FONDO VIVO</code></sub>
</p>

<p align="center">
  <img src="assets/burbujas-deck.png" alt="Burbujas de los agentes que trabajan, abajo a la izquierda de la pantalla del Deck" width="88%">
  <br><sub><code>LAS BURBUJAS · LOS AGENTES QUE TRABAJAN AHORA, CON SU AVATAR DE FREECANVAS</code></sub>
</p>

Las burbujas necesitan `~/.config/hapticos/freecanvas.json` en el Deck (`{"url": "http://<maestro>:3002", "key":
"<frase de acceso del tablero>"}`, modo 0600). Sin ese archivo no se muestran y lo demas sigue igual.

---

### `01` &nbsp; EL HALLAZGO

> **El firmware sintetiza a ~4075 muestras por segundo.** Lo que se pida por encima de ~2037 Hz no suena:
> se **refleja** a `4075 - f`. Pedir 3200 Hz da 875 Hz reales.

Lo medimos con un microfono externo junto al Deck (el del propio Deck no sirve para esto: tiene compuerta de ruido y
recoge la vibracion del chasis, no el sonido del aire).

| | |
|---|---|
| **Rango util** | 100 — 2000 Hz |
| **Zona fuerte** | 850 — 1350 Hz, hasta +40 dB sobre el ruido del cuarto |
| **Hueco** | 220 — 500 Hz, casi mudo |
| **Graves** | 150 — 250 Hz hacen vibrar todo el chasis: se sienten en las manos |
| **Latencia** | ~1,9 ms por orden USB, unas 500 ordenes por segundo entre los dos motores |
| **Lados** | motor `0` = trackpad **izquierdo**, `1` = **derecho** |

---

### `02` &nbsp; EL PROTOCOLO

La interfaz de fabricante del control (`28de:1205`, interfaz `1.2`, `/dev/hidrawN`) acepta *feature reports* de 64 bytes.
El comando `0xEA` toca un tono en un actuador:

```text
[0]    0xEA        comando haptico
[2]    lado        0 = izquierdo · 1 = derecho
[3]    0x03        tono
[5]    ganancia    int8 en dB · 0 = maximo normal · 0x80 = silencio
[6:8]  frecuencia  uint16 LE, Hz
[8:10] duracion    uint16 LE, ms · 0x7FFF = sostener
```

Se manda con `ioctl(HIDIOCSFEATURE)` y no hace falta `sudo`, porque `hidraw` ya trae permisos para el usuario.
**Nunca se pasa de 0 dB:** mas alla, los actuadores se pueden danar.

---

### `03` &nbsp; LO QUE HACE

| | |
|---|---|
| **MIDI** | Separa melodia y bajo por canal: la **melodia va al derecho** y el **bajo al izquierdo**. Transpone cada voz por octavas hacia la zona fuerte, quita la percusion y separa las notas repetidas. |
| **VOZ** | `espeak-ng` → LPC cada 10 ms → los dos primeros formantes. **F1 va al izquierdo y F2 al derecho**, un tono por motor, asi ninguno reparte su fuerza. Las sibilantes salen como rafagas agudas. |
| **LATIDO** | *Lub-dub* en los dos trackpads, de 30 a 200 latidos por minuto. |
| **AVISOS** | `exito` · `error` · `atencion` · `pregunta` · `droide`: sonidos cortos sin palabras. `droide` son pitidos y trinos de robot, distintos cada vez. |
| **PANTALLA** | Una franja con la estetica del panel, encima del video de fondo: quien manda, que suena y en que va. |

---

### `04` &nbsp; EL PANEL

<p align="center">
  <img src="assets/panel.png" alt="El panel web HAPTICAvox con el monitor en vivo" width="100%">
</p>

Pagina brutalista de terminal servida por el propio Deck en `:8484`:

- **Monitor en vivo:** la nota o frecuencia de cada motor en letra enorme.
- **Secciones:** `01 Voz`, `02 Latido`, `03 Canciones` (con subida de `.mid`), `04 Laboratorio` y `05 API`.
- **`DETENER`:** una banda de peligro fija abajo de la pantalla.

Lo que llega desde fuera aparece marcado **`VIA <QUIEN>`**.

---

### `05` &nbsp; API

Base `http://<deck>:8484/api/v1`. Todo `POST` lleva `Authorization: Bearer <token>`; leer el estado y la lista de
canciones es libre. El primer token se genera con el boton de la seccion `05` del panel.

| Metodo | Ruta | |
|---|---|---|
| `POST` | `/decir` | `{texto, voz, vel}`, o el texto plano como cuerpo |
| `POST` | `/midi` | un MIDI crudo como cuerpo · `?nombre= &guardar=1 &mono=1` |
| `POST` | `/tocar` | `{nombre}` de una cancion de la lista |
| `POST` | `/nota` | `{nota \| hz, ms, lado, etiqueta}`, para entrada en vivo |
| `POST` | `/latido` | `{bpm, hz, seg}` |
| `POST` | `/pantalla` | `{mostrar: true \| false}`: prende o apaga la franja en el Deck |
| `POST` | `/detener` | corta lo que suene |
| `GET` | `/estado` | `{tipo, titulo, origen, pos, len, izq, der, pantalla}` |
| `GET` | `/canciones` | `[{nombre, seg}]` |

Con `?esperar=1` la respuesta llega cuando termina de sonar, para encadenar acciones desde un script.

```sh
curl -X POST -H "Authorization: Bearer $HX_TOKEN" http://deck:8484/api/v1/decir \
  -d '{"texto":"se cayo la oficina"}'
```

---

### `06` &nbsp; MCP: QUE LOS AGENTES TE HABLEN

El mismo servidor expone **MCP** (*streamable HTTP*) en `/mcp`, para que cualquier agente del fleet le diga algo a
Andres en voz alta:

```sh
claude mcp add --transport http --scope user deck http://deck:8484/mcp \
  --header "Authorization: Bearer $HX_TOKEN"
```

Herramientas: `decir` · `aviso` · `tocar_cancion` · `listar_canciones` · `latido` · `estado` · `detener`.
**Los mensajes de varios agentes hacen cola:** el segundo espera al primero, no lo corta.

---

### `07` &nbsp; CLIENTE DE TECLADO (WINDOWS)

`cmd/teclado-win` es una app de bandeja sin consola, con un hook global de teclado.

- **Modo nota:** cada tecla toca una nota en el Deck, en la escala de Sol mayor entre 784 y 1976 Hz, la zona fuerte.
- **Modo decir:** el Deck pronuncia cada tecla.
- **Atajos:** `Ctrl+Alt+K` pausa, `Ctrl+Alt+M` cambia de modo y `Ctrl+Alt+Q` cierra.

---

### `08` &nbsp; ESTRUCTURA

```text
haptic/          driver: hidraw + reporte 0xEA
midi/            lector de Standard MIDI Files
player/          arreglo a dos voces + reproduccion en tiempo real
voz/             espeak-ng -> LPC -> formantes
cmd/panel/       servidor web + API + MCP (+ index.html embebido)
cmd/sonda/       pruebas de laboratorio por CLI
cmd/tocar/       MIDI por CLI
cmd/hablar/      voz por CLI
cmd/teclado-win/ cliente de bandeja para Windows
deck/            fondo-vivo.py (franja y burbujas de agentes en pantalla) + unidades systemd del Deck
```

### `09` &nbsp; COMPILAR Y DESPLEGAR

```sh
CGO_ENABLED=0 go build -trimpath -o bin/panel ./cmd/panel
GOOS=windows CGO_ENABLED=0 go build -trimpath -ldflags "-H=windowsgui -s -w" -o bin/teclado-deck.exe ./cmd/teclado-win

# en el Deck (Bazzite / SteamOS, usuario normal, sin sudo)
scp bin/panel deck:~/haptic/panel.new && ssh deck 'mv ~/haptic/panel.new ~/haptic/panel && systemctl --user restart hapticos-panel'
```

---

### `///` CREDITOS

- [os6/nospeaker](https://github.com/os6/nospeaker): la idea de la voz por formantes, en el trackpad de la MacBook.
- [CrazyCritic89/SteamHapticsSinger](https://github.com/CrazyCritic89/SteamHapticsSinger): el comando `0xEA` del Deck. Aqui corregimos el calculo de la frecuencia, que en ese proyecto desafina un poco.

### `///` LICENCIA

[MIT](LICENSE). Gratis: si quieres que tu Steam Deck hable, es tuyo.

<p align="center"><br><code>HAPTICA·VOX &nbsp;///&nbsp; NINGUNA BOCINA ® &nbsp;///&nbsp; 2026</code></p>
