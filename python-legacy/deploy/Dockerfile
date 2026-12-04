FROM python:3.12-alpine

RUN apk add --no-cache \
      bluez \
      dbus \
      libffi-dev \
      tzdata

ENV TZ=Asia/Shanghai

WORKDIR /app
RUN pip install --no-cache-dir bleak

COPY advertising.py bodycomp.py protocol.py server.py capture.py profiles.json /app/

EXPOSE 8099
CMD ["python", "server.py"]
